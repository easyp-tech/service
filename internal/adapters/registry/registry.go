// Package registry provides a registry for EasyP plugin server.
package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"

	"github.com/easyp-tech/service/internal/core"
	"github.com/easyp-tech/service/internal/database"
	"github.com/easyp-tech/service/internal/monitor"
	"github.com/easyp-tech/service/internal/plugarchive"
	"github.com/easyp-tech/service/internal/safe"
)

const (
	numPipesReader = 2
	stderrLimit    = 1 * 1024 * 1024

	// tmpDirName is where archives are staged inside pluginsDir. The leading
	// dot keeps it out of the "{group}/{name}/{version}" layout the cache walk
	// and the plugin lookup both assume.
	tmpDirName = ".tmp"
	dirPerm    = 0o750

	// checksumMarkerName is the file in an unpacked version directory recording
	// the sha256 of the archive it came from. A directory whose marker differs
	// from the registry's checksum was unpacked from an archive that has since
	// been republished, and is fetched again. The leading dot keeps it clear of
	// anything a plugin bundle ships at its root.
	checksumMarkerName = ".sha256"
	markerPerm         = 0o644

	// pluginCapAdvisoryLock serialises registrations under a licence ceiling,
	// across replicas: the count and the insert run under it in one
	// transaction. Transaction scoped, so it is released on commit or rollback
	// and never left on a pooled connection.
	pluginCapAdvisoryLock int64 = 7310452861093327

	// downloadFlightTimeout bounds a singleflight S3 fetch and unpack once
	// detached from the first caller's deadline, so a short-lived caller
	// cancelling cannot abort the download for concurrent callers while a
	// stalled object store still terminates cleanly.
	downloadFlightTimeout = 2 * time.Minute
)

// Registry package errors.
//
// The three that describe a bad plugin configuration wrap core.ErrInvalidConfig
// so that ErrorToStatus classifies them. They used to wrap nothing, which meant
// every errors.Is in the converter missed them and a client sending a malformed
// config was told codes.Internal — "the server broke" — for its own mistake.
// The wrapping is what carries the classification across the package boundary;
// the distinct sentinels stay because tests and callers here match on them
// individually.
var (
	ErrEmptyConfig      = fmt.Errorf("%w: empty config", core.ErrInvalidConfig)
	ErrEmptyCommand     = fmt.Errorf("%w: empty command array", core.ErrInvalidConfig)
	ErrInvalidConfig    = fmt.Errorf("%w", core.ErrInvalidConfig)
	ErrEmptyPluginsDir  = errors.New("pluginsDir cannot be empty")
	ErrChecksumMismatch = core.ErrChecksumMismatch
)

var (
	_ core.Registry = &Registry{}
	_ core.Plugin   = &plugin{}
)

type (
	// PluginConfig represents the complete plugin configuration.
	PluginConfig struct {
		Command []string          `json:"command"`
		Env     map[string]string `json:"env,omitempty"`
		Timeout string            `json:"timeout,omitempty"`
		// Sha256 is the hex-encoded checksum of the plugin archive
		// ({group}/{name}/{version}/plugin.tgz), verified after every download
		// before unpacking. The service records it at registration from the
		// object in binary storage; a caller may send it too, and then
		// registration fails unless the stored object has exactly that one.
		Sha256 string `json:"sha256,omitempty"`
	}

	// Registry is a registry for EasyP plugin server.
	Registry struct {
		db         *database.SQL
		pluginsDir string
		// tmpDir holds archives mid-download. It sits inside pluginsDir so that
		// the download and the unpacked result land on the same volume: the
		// default os.TempDir() is the container's writable layer, charged
		// against ephemeral-storage rather than the plugin volume, and an
		// archive is a few hundred megabytes with several downloads in flight.
		tmpDir        string
		maxOutputSize int64
		storage       core.BinaryStorage
		downloads     singleflight.Group
		cache         *pluginCache
		guard         *safe.Guard
	}

	// plugin is a plugin in the registry.
	plugin struct {
		ID        uuid.UUID       `db:"id"`
		GroupName string          `db:"group_name"`
		Name      string          `db:"name"`
		Version   string          `db:"version"`
		Config    json.RawMessage `db:"config"`
		Tags      pq.StringArray  `db:"tags"`
		CreatedAt time.Time       `db:"created_at"`

		maxOutputSize int64        `db:"-"`
		pluginConfig  PluginConfig `db:"-"`
		guard         *safe.Guard  `db:"-"`
		// workRoot holds one private working directory per run; see Generate.
		workRoot string `db:"-"`
	}
)

// ValidateConfig checks if the given config is valid.
func ValidateConfig(config json.RawMessage, pluginsDir string) error {
	if len(config) == 0 {
		return ErrEmptyConfig
	}

	var pConfig PluginConfig
	unmarshalErr := json.Unmarshal(config, &pConfig)
	if unmarshalErr != nil {
		return fmt.Errorf("%w: json.Unmarshal config: %w", ErrInvalidConfig, unmarshalErr)
	}

	if len(pConfig.Command) == 0 {
		return ErrEmptyCommand
	}

	// The executable, and only the executable. This used to accept a command
	// where *any* element resolved inside plugins_dir, which meant
	// ["/bin/sh", "-c", "…", "/plugins/x"] passed: the trailing argument
	// satisfied the check and /bin/sh was what actually ran. Registration is
	// already privileged — it takes a write token — but that made a write token
	// equivalent to arbitrary code execution as the service account, in a
	// process holding the database DSN and the object-storage credentials in
	// its environment. Arguments stay unconstrained; a plugin is entitled to
	// its own command line.
	cleanedPluginsDir := filepath.Clean(pluginsDir)
	executable := filepath.Clean(pConfig.Command[0])

	// Lexical containment, not EvalSymlinks: with object storage configured the
	// binary is downloaded on first use, so at registration time the path
	// routinely does not exist yet and resolving it would reject every
	// legitimate `plugins publish` run against an empty cache. The symlink
	// half of the problem is closed where it is actually created — see
	// plugarchive.extractSymlink, which refuses a link out of the archive — and
	// again at execution time in ensureBinary.
	if executable != cleanedPluginsDir &&
		!strings.HasPrefix(executable, cleanedPluginsDir+string(filepath.Separator)) {
		return fmt.Errorf(
			"%w: command[0] must be the plugin executable inside %s, got %q",
			ErrInvalidConfig,
			pluginsDir,
			pConfig.Command[0],
		)
	}

	return nil
}

// New build and returns a new Registry.
func New(
	ctx context.Context,
	db *database.SQL,
	pluginsDir string,
	maxOutputSize int64,
	bStorage core.BinaryStorage,
	cacheOpts CacheOptions,
) (*Registry, error) {
	if pluginsDir == "" {
		return nil, ErrEmptyPluginsDir
	}

	// Absolute before anything is derived from it. The command a version is
	// registered with is built from this path, and a plugin runs in a private
	// working directory under .tmp: with plugins_dir "./plugins" the stored
	// command was "plugins/g/n/v/plugin", which resolves against that private
	// directory and fails as "no such file or directory" on every generation.
	pluginsDir, err := filepath.Abs(pluginsDir)
	if err != nil {
		return nil, fmt.Errorf("resolving plugins_dir: %w", err)
	}

	guard := safe.NewGuard(cacheOpts.Registry, cacheOpts.Namespace)

	tmpDir := filepath.Join(pluginsDir, tmpDirName)
	err = os.MkdirAll(tmpDir, dirPerm)
	if err != nil {
		return nil, fmt.Errorf("creating the archive staging directory: %w", err)
	}

	var cache *pluginCache

	// Eviction only makes sense with object storage behind it: without one the
	// unpacked files are the only copy of the artifact, and removing them would
	// lose the plugin rather than free a cache.
	if bStorage != nil {
		cache = newPluginCache(pluginsDir, cacheOpts)
		// Scanning an existing cache walks every unpacked file, so it runs in the
		// background rather than delaying readiness. It reads whatever is on the
		// volume, including whatever a previous run left half-written, so it goes
		// behind the barrier: a panic here would otherwise end the process during
		// startup, before anything had a chance to serve.
		guard.Go(ctx, "plugin_cache.warm", func() { cache.warm(ctx) })
	}

	return &Registry{
		db:            db,
		pluginsDir:    pluginsDir,
		tmpDir:        tmpDir,
		maxOutputSize: maxOutputSize,
		storage:       bStorage,
		cache:         cache,
		guard:         guard,
	}, nil
}

// Get implements core.Registry.
func (r *Registry) Get(ctx context.Context, pluginGroup, pluginName, pluginVersion string) (core.Plugin, error) {
	dbFormat := plugin{}

	if pluginVersion == "latest" {
		resolved, err := r.latestVersion(ctx, pluginGroup, pluginName)
		if err != nil {
			return nil, err
		}

		pluginVersion = resolved
	}

	query := "select id, group_name, name, version, config, tags, created_at from plugins where group_name = $1 and name = $2 and version = $3"
	args := []any{pluginGroup, pluginName, pluginVersion}

	err := r.db.NoTxContext(ctx, func(conn *sqlx.DB) error {
		return conn.GetContext(ctx, &dbFormat, query, args...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s/%s:%s", core.ErrNotFound, pluginGroup, pluginName, pluginVersion)
		}

		return nil, fmt.Errorf("r.db.NoTxContext(Get): %w", err)
	}

	// Parse plugin configuration
	if len(dbFormat.Config) > 0 {
		err := json.Unmarshal(dbFormat.Config, &dbFormat.pluginConfig)
		if err != nil {
			return nil, fmt.Errorf("json.Unmarshal config: %w", err)
		}
	}

	err = r.ensureBinary(ctx, &dbFormat)
	if err != nil {
		return nil, err
	}

	// Containment, checked once more now that the file is actually on disk.
	//
	// ValidateConfig can only judge the path lexically — at registration time,
	// with object storage configured, the binary has usually not been
	// downloaded yet. Here it has, so the link can be resolved: this is what
	// catches a plugins_dir path that resolves out of the tree, whether the
	// link arrived in an archive predating the guard in plugarchive or was
	// planted by something with write access to the volume.
	err = r.checkExecutableContained(&dbFormat)
	if err != nil {
		return nil, err
	}

	dbFormat.maxOutputSize = r.maxOutputSize
	dbFormat.guard = r.guard
	dbFormat.workRoot = r.tmpDir

	return &dbFormat, nil
}

// latestVersion resolves `latest` to the newest registered version of a plugin.
//
// It used to be `order by version desc limit 1` on a text column, which sorts
// characters, not numbers: v1.36.9 came out ahead of v1.36.11, so `latest`
// served an old release for every plugin whose versions crossed a digit
// boundary. The versions are compared as numbers here instead; one plugin has
// at most a few dozen of them, so reading them all costs nothing.
func (r *Registry) latestVersion(ctx context.Context, pluginGroup, pluginName string) (string, error) { //nolint:funcorder,lll // helper for Get above
	var versions []string

	err := r.db.NoTxContext(ctx, func(conn *sqlx.DB) error {
		return conn.SelectContext(ctx, &versions,
			"select version from plugins where group_name = $1 and name = $2", pluginGroup, pluginName)
	})
	if err != nil {
		return "", fmt.Errorf("r.db.NoTxContext(latestVersion): %w", err)
	}

	if len(versions) == 0 {
		return "", fmt.Errorf("%w: %s/%s:latest", core.ErrNotFound, pluginGroup, pluginName)
	}

	return newestVersion(versions), nil
}

// newestVersion returns the highest of versions shaped vX.Y or vX.Y.Z, compared
// component by component as numbers; a missing patch counts as zero.
//
// Equal numbers (v33.1 beside v33.1.0) fall back to comparing the strings, so
// the choice does not depend on the order the database returned them in. A
// value that does not parse ranks below every one that does — registration
// refuses such versions, so one could only be a row older than that check.
func newestVersion(versions []string) string {
	best := versions[0]
	bestParts, bestOK := versionParts(best)

	for _, candidate := range versions[1:] {
		parts, ok := versionParts(candidate)

		var newer bool

		switch {
		case ok != bestOK:
			newer = ok
		case !ok:
			newer = candidate > best
		default:
			cmp := compareVersionParts(parts, bestParts)
			newer = cmp > 0 || (cmp == 0 && candidate > best)
		}

		if newer {
			best, bestParts, bestOK = candidate, parts, ok
		}
	}

	return best
}

// versionParts splits vX.Y or vX.Y.Z into its numbers.
func versionParts(version string) ([3]int, bool) {
	var parts [3]int

	fields := strings.Split(strings.TrimPrefix(version, "v"), ".")
	if !strings.HasPrefix(version, "v") || len(fields) < 2 || len(fields) > len(parts) {
		return parts, false
	}

	for idx, field := range fields {
		n, err := strconv.Atoi(field)
		if err != nil || n < 0 || field[0] == '+' {
			return parts, false
		}

		parts[idx] = n
	}

	return parts, true
}

// compareVersionParts orders two parsed versions: negative, zero or positive.
func compareVersionParts(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}

			return 1
		}
	}

	return 0
}

// archiveKey returns the storage object key for a plugin archive.
func archiveKey(group, name, version string) string {
	return path.Join(group, name, version, "plugin.tgz")
}

// verifyChecksum compares the sha256 of the file at binPath with the expected
// hex-encoded checksum. An empty expected checksum skips verification
// (plugins registered without a binary have no recorded checksum).
func verifyChecksum(binPath, expected string) error {
	if expected == "" {
		return nil
	}

	file, err := os.Open(binPath)
	if err != nil {
		return fmt.Errorf("os.Open: %w", err)
	}
	defer func() { _ = file.Close() }()

	hasher := sha256.New()
	_, err = io.Copy(hasher, file)
	if err != nil {
		return fmt.Errorf("io.Copy: %w", err)
	}

	actual := hex.EncodeToString(hasher.Sum(nil))
	if actual != expected {
		return fmt.Errorf("%w: expected %s, got %s", ErrChecksumMismatch, expected, actual)
	}

	return nil
}

// List implements core.Registry.
func (r *Registry) List(ctx context.Context, filter core.PluginFilter, page core.PluginPage) ([]core.PluginInfo, error) {
	var plugins []plugin
	query := "select id, group_name, name, version, tags, created_at from plugins where 1=1"
	var args []any
	argID := 1

	if filter.Group != "" {
		query += fmt.Sprintf(" and group_name = $%d", argID)
		args = append(args, filter.Group)
		argID++
	}
	if filter.Name != "" {
		query += fmt.Sprintf(" and name = $%d", argID)
		args = append(args, filter.Name)
		argID++
	}
	if filter.Version != "" {
		query += fmt.Sprintf(" and version = $%d", argID)
		args = append(args, filter.Version)
		argID++
	}

	if len(filter.Tags) > 0 {
		var nonEmptyTags []string
		for _, t := range filter.Tags {
			if t != "" {
				nonEmptyTags = append(nonEmptyTags, t)
			}
		}
		if len(nonEmptyTags) > 0 {
			query += fmt.Sprintf(" and tags @> $%d", argID)
			args = append(args, pq.Array(nonEmptyTags))
			argID++
		}
	}

	// Keyset continuation: the row comparison resumes exactly after the last
	// row of the previous page and is served by the same unique index that
	// backs the ORDER BY, so a page deep in the listing costs the same as the
	// first one — unlike OFFSET, which re-reads everything it skips.
	if page.After != nil {
		groupArg := argID
		nameArg := groupArg + 1
		versionArg := nameArg + 1
		query += fmt.Sprintf(" and (group_name, name, version) > ($%d, $%d, $%d)", groupArg, nameArg, versionArg)
		args = append(args, page.After.Group, page.After.Name, page.After.Version)
		argID = versionArg + 1
	}

	// The order is the uniqueness key of the table, so it is total: without a
	// tie-breaking total order, rows could repeat or vanish between pages.
	query += " order by group_name, name, version"

	if page.Size > 0 {
		query += fmt.Sprintf(" limit $%d", argID)
		args = append(args, page.Size)
	}

	err := r.db.NoTxContext(ctx, func(conn *sqlx.DB) error {
		return conn.SelectContext(ctx, &plugins, query, args...)
	})
	if err != nil {
		return nil, fmt.Errorf("r.db.NoTxContext(List): %w", err)
	}

	result := make([]core.PluginInfo, 0, len(plugins))
	for _, p := range plugins {
		result = append(result, *p.Info(ctx))
	}

	return result, nil
}

// Close database connection.
func (r *Registry) Close() error {
	err := r.db.Close()
	if err != nil {
		return fmt.Errorf("db.Close: %w", err)
	}

	return nil
}

// Health checks the health of the registry.
func (r *Registry) Health(ctx context.Context) error {
	err := r.db.NoTxContext(ctx, func(conn *sqlx.DB) error {
		return conn.PingContext(ctx)
	})
	if err != nil {
		return fmt.Errorf("db.NoTxContext(Health): %w", err)
	}

	return nil
}

// DB returns the underlying *database.SQL connection.
func (r *Registry) DB() *database.SQL { return r.db }

// readPipes reads stdout and stderr in parallel up to limits and returns data.
//
// Both readers sit behind the panic barrier, and `defer wg.Done()` is the
// outermost defer in each so that it runs whatever happens. Get that wrong and a
// panic here stops being a crash and becomes a hang: wg.Wait would never return
// and the generation would occupy its slot until the request deadline, which is
// a worse failure than the one being fixed.
func readPipes(
	ctx context.Context, guard *safe.Guard, stdout io.Reader, stderr io.Reader, maxStdout int64,
) ([]byte, []byte, error) {
	var stdoutData, stderrData []byte
	var stdoutErr, stderrErr error

	var wg sync.WaitGroup
	wg.Add(numPipesReader)

	go func() {
		defer wg.Done()

		guard.Do(ctx, "plugin.read_stdout", func() {
			lr := io.LimitReader(stdout, maxStdout+1)
			stdoutData, stdoutErr = io.ReadAll(lr)
		})
	}()

	go func() {
		defer wg.Done()

		guard.Do(ctx, "plugin.read_stderr", func() {
			lr := io.LimitReader(stderr, stderrLimit)
			stderrData, stderrErr = io.ReadAll(lr)
		})
	}()

	wg.Wait()

	if stdoutErr != nil {
		return nil, nil, fmt.Errorf("failed to read plugin stdout: %w", stdoutErr)
	}

	if stderrErr != nil {
		return nil, nil, fmt.Errorf("failed to read plugin stderr: %w", stderrErr)
	}

	return stdoutData, stderrData, nil
}

// Generate implements core.Plugin.
func (p *plugin) Generate(ctx context.Context, req *pluginpb.CodeGeneratorRequest) (*pluginpb.CodeGeneratorResponse, error) {
	requestData, err := proto.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("%w: proto.Marshal: %w", core.ErrGenerationFailed, err)
	}

	if len(p.pluginConfig.Command) == 0 {
		return nil, fmt.Errorf("%w: plugin configuration has no command specified", core.ErrInvalidPluginName)
	}

	// 1. Handle per-plugin custom timeout
	if p.pluginConfig.Timeout != "" {
		timeoutDuration, err := time.ParseDuration(p.pluginConfig.Timeout)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid plugin timeout %q: %w", core.ErrGenerationFailed, p.pluginConfig.Timeout, err)
		}

		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeoutDuration)

		defer cancel()
	}

	// 2. Prepare command execution
	cmd, cleanup, err := p.command(ctx, requestData)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	// Stdout and stderr pipes
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("%w: cmd.StdoutPipe: %w", core.ErrGenerationFailed, err)
	}

	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("%w: cmd.StderrPipe: %w", core.ErrGenerationFailed, err)
	}

	// Start command
	startErr := cmd.Start()
	if startErr != nil {
		if errors.Is(startErr, exec.ErrNotFound) {
			return nil, fmt.Errorf("%w: plugin binary not found: %w", core.ErrNotFound, startErr)
		}

		if errors.Is(startErr, os.ErrPermission) {
			return nil, fmt.Errorf("%w: permission denied to execute plugin: %w", core.ErrGenerationFailed, startErr)
		}

		return nil, fmt.Errorf("%w: cmd.Start: %w", core.ErrGenerationFailed, startErr)
	}

	// Ensure process group is killed when we exit (e.g. on context timeout / cancellation)
	doneChan := make(chan struct{})
	defer close(doneChan)

	p.guard.Go(ctx, "plugin.kill_process_group", func() {
		select {
		case <-ctx.Done():
			if cmd.Process != nil {
				// Kill the entire process group (pgid is negative PID)
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		case <-doneChan:
		}
	})

	// Read outputs concurrently with size limits.
	stdoutData, stderrData, readErr := readPipes(ctx, p.guard, stdoutPipe, stderrPipe, p.maxOutputSize)
	if readErr != nil {
		return nil, readErr
	}

	// Wait for process to exit
	waitErr := cmd.Wait()

	// Check if context was cancelled/timed out
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%w: context error: %w", core.ErrGenerationFailed, ctx.Err())
	}

	// Process output limits
	if int64(len(stdoutData)) > p.maxOutputSize {
		return nil, fmt.Errorf("%w: plugin execution failed: output limit exceeded (max %d bytes)", core.ErrGenerationFailed, p.maxOutputSize)
	}

	if waitErr != nil {
		if _, ok := errors.AsType[*exec.ExitError](waitErr); ok {
			return nil, fmt.Errorf("%w: plugin execution failed: %w, stderr: %s", core.ErrGenerationFailed, waitErr, string(stderrData))
		}

		if strings.Contains(waitErr.Error(), "not found") || strings.Contains(waitErr.Error(), "no such file") {
			return nil, fmt.Errorf("%w: plugin binary not found: %w", core.ErrNotFound, waitErr)
		}

		if strings.Contains(waitErr.Error(), "permission denied") {
			return nil, fmt.Errorf("%w: permission denied to execute plugin: %w", core.ErrGenerationFailed, waitErr)
		}

		return nil, fmt.Errorf("%w: plugin execution failed: %w, stderr: %s", core.ErrGenerationFailed, waitErr, string(stderrData))
	}

	var response pluginpb.CodeGeneratorResponse
	err = proto.Unmarshal(stdoutData, &response)
	if err != nil {
		return nil, fmt.Errorf("%w: proto.Unmarshal: %w", core.ErrGenerationFailed, err)
	}

	return &response, nil
}

// command builds the plugin process: its configured command line, only its
// configured environment, the request on stdin and a process group of its own.
// The returned cleanup removes the run's working directory.
//
// The working directory is private, writable and removed after the run. Without
// one the plugin inherited the service's cwd, which is / in the image and not
// writable by its user — and some plugins write there: betterproto creates its
// output package directories relative to cwd and failed on every request. It
// also keeps whatever a plugin leaves behind out of the service's way and out of
// the next run's.
func (p *plugin) command(ctx context.Context, requestData []byte) (*exec.Cmd, func(), error) { //nolint:funcorder,lll // helper for Generate above
	workDir, err := os.MkdirTemp(p.workRoot, "run-*")
	if err != nil {
		return nil, nil, fmt.Errorf("%w: creating a working directory: %w", core.ErrGenerationFailed, err)
	}

	//nolint:gosec // The command is validated by ValidateConfig and retrieved from the registry database.
	cmd := exec.CommandContext(ctx, p.pluginConfig.Command[0], p.pluginConfig.Command[1:]...)

	// Clean env, only propagate configured env variables
	cmd.Env = make([]string, 0, len(p.pluginConfig.Env))
	for k, v := range p.pluginConfig.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	cmd.Stdin = bytes.NewReader(requestData)
	cmd.Dir = workDir

	// Process group isolation (Unix-specific pgid setup)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	return cmd, func() { _ = os.RemoveAll(workDir) }, nil
}

// Create implements core.Registry.
func (r *Registry) Create(
	ctx context.Context, req core.CreatePluginRequest, maxPlugins int,
) (*core.PluginInfo, error) {
	// Before the transaction: completing the config asks object storage for the
	// archive's checksum, and that round trip has no business holding a lock
	// every other registration is waiting on.
	config, err := r.prepareConfig(ctx, req.Group, req.Name, req.Version, req.Config)
	if err != nil {
		return nil, err
	}

	req.Config = config

	var plug plugin

	if maxPlugins == core.LicenseUnlimited {
		err = r.db.NoTxContext(ctx, func(conn *sqlx.DB) error {
			return insertPlugin(ctx, conn, req, &plug)
		})
	} else {
		err = r.db.Tx(ctx, nil, func(tx *sqlx.Tx) error {
			return insertPluginWithin(ctx, tx, req, maxPlugins, &plug)
		})
	}

	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return nil, fmt.Errorf("%w: %s/%s:%s", core.ErrAlreadyExists, req.Group, req.Name, req.Version)
		}

		return nil, fmt.Errorf("registry.Create: %w", err)
	}

	return &core.PluginInfo{
		ID:        plug.ID,
		Group:     plug.GroupName,
		Name:      plug.Name,
		Version:   plug.Version,
		Tags:      []string(plug.Tags),
		CreatedAt: plug.CreatedAt,
	}, nil
}

// sqlxQueryer is what insertPlugin needs from a connection or a transaction.
type sqlxQueryer interface {
	QueryRowxContext(ctx context.Context, query string, args ...any) *sqlx.Row
}

// insertPlugin writes one version and scans the stored row into plug.
func insertPlugin(ctx context.Context, q sqlxQueryer, req core.CreatePluginRequest, plug *plugin) error {
	err := q.QueryRowxContext(ctx,
		`INSERT INTO plugins (group_name, name, version, config, tags)
                 VALUES ($1, $2, $3, $4, $5)
                 RETURNING id, group_name, name, version, tags, created_at`,
		req.Group, req.Name, req.Version, req.Config, pq.Array(req.Tags),
	).StructScan(plug)
	if err != nil {
		return fmt.Errorf("inserting plugin: %w", err)
	}

	return nil
}

// insertPluginWithin inserts under the licence ceiling: it takes the
// registration lock, counts what is there and inserts only below maxPlugins.
// Every registration under a ceiling goes through the same lock, so the count
// one of them sees includes everything the others committed.
func insertPluginWithin(
	ctx context.Context, tx *sqlx.Tx, req core.CreatePluginRequest, maxPlugins int, plug *plugin,
) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", pluginCapAdvisoryLock)
	if err != nil {
		return fmt.Errorf("pg_advisory_xact_lock: %w", err)
	}

	var current int

	err = tx.GetContext(ctx, &current, "SELECT count(*) FROM plugins")
	if err != nil {
		return fmt.Errorf("counting plugins: %w", err)
	}

	if current >= maxPlugins {
		return fmt.Errorf("%w: current %d, limit %d", core.ErrMaxPluginsExceeded, current, maxPlugins)
	}

	return insertPlugin(ctx, tx, req, plug)
}

// configWithChecksum returns config JSON with the sha256 field set, preserving
// all other fields as-is.
func configWithChecksum(config json.RawMessage, checksumHex string) (json.RawMessage, error) {
	var raw map[string]any
	err := json.Unmarshal(config, &raw)
	if err != nil {
		return nil, fmt.Errorf("json.Unmarshal: %w", err)
	}

	raw["sha256"] = checksumHex

	updated, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("json.Marshal: %w", err)
	}

	return updated, nil
}

// Update implements core.Registry.
func (r *Registry) Update(ctx context.Context, req core.UpdatePluginRequest) (*core.PluginInfo, error) {
	if !req.UpdateConfig && !req.UpdateTags {
		return nil, fmt.Errorf(
			"%w: update_mask selects no updatable field; the paths are \"config\" and \"tags\"",
			core.ErrInvalidConfig,
		)
	}

	config := req.Config

	// Completed exactly as Create completes it, checksum included.
	//
	// Update once skipped the checksum, and the omission disabled integrity
	// checking rather than reporting anything: the sha256 lives inside the
	// config document, replacing the config dropped it, and verifyChecksum
	// treats an empty expected value as "nothing to check". So one UpdatePlugin
	// carrying a config without sha256 — which is every config a client writes
	// by hand — permanently turned off verification of that plugin's binary,
	// with no error and no log line.
	//
	// It is also how a republished archive takes effect: the new checksum lands
	// here, and every replica's ensureBinary sees its unpacked copy go stale.
	if req.UpdateConfig {
		prepared, err := r.prepareConfig(ctx, req.Group, req.Name, req.Version, config)
		if err != nil {
			return nil, err
		}

		config = prepared
	}

	// Built from the mask, so an unselected column is not written at all —
	// as opposed to being written back with whatever the caller left empty.
	// Only generated placeholders and fixed column names reach the string;
	// every value goes through a parameter.
	// Two columns the mask can select, and at most five parameters: those two
	// plus the three that identify the row.
	const (
		updatableColumns = 2
		maxArgs          = 5
	)

	setClauses := make([]string, 0, updatableColumns)
	args := make([]any, 0, maxArgs)

	if req.UpdateConfig {
		args = append(args, config)
		setClauses = append(setClauses, fmt.Sprintf("config = $%d", len(args)))
	}

	if req.UpdateTags {
		args = append(args, pq.Array(req.Tags))
		setClauses = append(setClauses, fmt.Sprintf("tags = $%d", len(args)))
	}

	// Positions recorded as each is appended: how many parameters precede them
	// depends on the mask, and counting back from the end is the kind of
	// arithmetic that survives one edit and not the next.
	args = append(args, req.Group)
	groupArg := len(args)

	args = append(args, req.Name)
	nameArg := len(args)

	args = append(args, req.Version)
	versionArg := len(args)

	query := fmt.Sprintf(
		`UPDATE plugins SET %s
		 WHERE group_name = $%d AND name = $%d AND version = $%d
		 RETURNING id, group_name, name, version, tags, created_at`,
		strings.Join(setClauses, ", "), groupArg, nameArg, versionArg,
	)

	var plug plugin

	err := r.db.NoTxContext(ctx, func(conn *sqlx.DB) error {
		return conn.QueryRowxContext(ctx, query, args...).StructScan(&plug)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s/%s:%s", core.ErrNotFound, req.Group, req.Name, req.Version)
		}

		return nil, fmt.Errorf("r.db.NoTxContext(Update): %w", err)
	}

	return &core.PluginInfo{
		ID:        plug.ID,
		Group:     plug.GroupName,
		Name:      plug.Name,
		Version:   plug.Version,
		Tags:      []string(plug.Tags),
		CreatedAt: plug.CreatedAt,
	}, nil
}

// Delete implements core.Registry.
func (r *Registry) Delete(ctx context.Context, group, name, version string) error {
	err := r.db.NoTxContext(ctx, func(conn *sqlx.DB) error {
		result, err := conn.ExecContext(ctx,
			`DELETE FROM plugins WHERE group_name = $1 AND name = $2 AND version = $3`,
			group, name, version,
		)
		if err != nil {
			return fmt.Errorf("r.db.NoTxContext(Delete): %w", err)
		}

		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("result.RowsAffected: %w", err)
		}

		if rows == 0 {
			return fmt.Errorf("%w: %s/%s:%s", core.ErrNotFound, group, name, version)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("db.NoTxContext(Delete): %w", err)
	}

	r.cleanupBinary(ctx, group, name, version)

	return nil
}

// prepareConfig completes a plugin config with what the service can work out on
// its own, then validates it.
//
// The command defaults to the entrypoint of the version directory —
// {plugins_dir}/{group}/{name}/{version}/plugin — which is the only place an
// archive is ever unpacked to. Making clients spell it out meant every client
// had to know the server's plugins_dir, and the CLI guessed it from a config
// file that was not necessarily the server's. An explicit command still wins:
// a plugin may need arguments.
//
// With binary storage the archive checksum is recorded as well; see
// attachArchiveChecksum.
func (r *Registry) prepareConfig(
	ctx context.Context, group, name, version string, config json.RawMessage,
) (json.RawMessage, error) {
	withCommand, err := withDefaultCommand(config, filepath.Join(r.pluginsDir, group, name, version, plugarchive.EntrypointName))
	if err != nil {
		return nil, err
	}

	validateErr := ValidateConfig(withCommand, r.pluginsDir)
	if validateErr != nil {
		return nil, fmt.Errorf("ValidateConfig: %w", validateErr)
	}

	if r.storage == nil {
		return withCommand, nil
	}

	withChecksum, err := r.attachArchiveChecksum(ctx, group, name, version, withCommand)
	if err != nil {
		return nil, fmt.Errorf("r.attachArchiveChecksum: %w", err)
	}

	return withChecksum, nil
}

// withDefaultCommand returns config with command set to entrypoint when it has
// none. An absent config counts as an empty one: with the command derived,
// group, name and version are all a registration needs.
func withDefaultCommand(config json.RawMessage, entrypoint string) (json.RawMessage, error) {
	raw := map[string]any{}

	if len(config) > 0 {
		err := json.Unmarshal(config, &raw)
		if err != nil {
			return nil, fmt.Errorf("%w: json.Unmarshal config: %w", ErrInvalidConfig, err)
		}

		// "null" unmarshals into a nil map rather than failing.
		if raw == nil {
			raw = map[string]any{}
		}
	}

	command, present := raw["command"]
	if present && command != nil {
		list, isList := command.([]any)
		if !isList || len(list) > 0 {
			// Malformed ones included: ValidateConfig reports those.
			return config, nil
		}
	}

	raw["command"] = []string{entrypoint}

	updated, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("json.Marshal: %w", err)
	}

	return updated, nil
}

// checkExecutableContained resolves the plugin entrypoint and refuses one that
// leaves pluginsDir. A plugin with no command is left alone: ValidateConfig
// rejects that at registration, and rows predating it are not made worse by
// being reported as an escape they are not.
func (r *Registry) checkExecutableContained(plug *plugin) error {
	if len(plug.pluginConfig.Command) == 0 {
		return nil
	}

	binPath := plug.pluginConfig.Command[0]

	resolved, err := filepath.EvalSymlinks(binPath)
	if err != nil {
		// Not found is the storage-less deployment's normal state for a plugin
		// nobody has installed; exec reports it with a better message than a
		// containment check could.
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("%w: resolving plugin executable: %w", core.ErrGenerationFailed, err)
	}

	root, err := filepath.EvalSymlinks(r.pluginsDir)
	if err != nil {
		return fmt.Errorf("%w: resolving plugins directory: %w", core.ErrGenerationFailed, err)
	}

	if resolved != root && !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
		return fmt.Errorf(
			"%w: plugin executable %q resolves to %q, outside %q",
			core.ErrInvalidConfig, binPath, resolved, root,
		)
	}

	return nil
}

// cleanupBinary removes the plugin archive from binary storage and the
// cached version directory from local disk. Cleanup is best-effort: the
// registry row is already gone, so failures are only logged. In local mode
// (no binary storage) files on disk are the only artifact source and are
// left untouched.
func (r *Registry) cleanupBinary(ctx context.Context, group, name, version string) {
	if r.storage == nil {
		return
	}

	key := archiveKey(group, name, version)
	err := r.storage.Delete(ctx, key)
	if err != nil {
		monitor.FromContext(ctx).Warn("failed to delete plugin archive from storage", "key", key, "error", err)
	}

	versionDir := filepath.Join(r.pluginsDir, group, name, version)
	err = os.RemoveAll(versionDir)
	if err != nil {
		monitor.FromContext(ctx).Warn("failed to delete local plugin directory", "path", versionDir, "error", err)
	}

	// Keep the accounting honest whether or not the removal succeeded: a
	// directory that is gone must not keep occupying the budget, and one that
	// refused to go will be re-measured on its next download.
	r.cache.forget(versionDir)
}

// Info implements core.Plugin.
func (p *plugin) Info(_ context.Context) *core.PluginInfo {
	return &core.PluginInfo{
		ID:        p.ID,
		Group:     p.GroupName,
		Name:      p.Name,
		Version:   p.Version,
		Tags:      []string(p.Tags),
		CreatedAt: p.CreatedAt,
	}
}

// ensureBinary makes the plugin entrypoint available locally. When it is
// missing, or was unpacked from an archive the registry no longer records, and
// binary storage is configured, the plugin archive is downloaded (concurrent
// requests for the same plugin are collapsed into a single download), its
// checksum recorded at registration is verified, and the archive is unpacked
// into the plugin version directory before anything is ever executed.
func (r *Registry) ensureBinary(ctx context.Context, plug *plugin) error {
	if r.storage == nil || len(plug.pluginConfig.Command) == 0 {
		return nil
	}

	binPath := plug.pluginConfig.Command[0]
	versionDir := filepath.Dir(binPath)
	expected := plug.pluginConfig.Sha256

	if unpackedCurrent(binPath, versionDir, expected) {
		// A cache hit is the signal that this plugin is in demand, and it is the
		// only one there is: eviction order must reflect use, not download time.
		r.cache.touch(versionDir)

		return nil
	}

	key := archiveKey(plug.GroupName, plug.Name, plug.Version)

	// singleflight collapses concurrent misses; DoChan with a detached bounded
	// context keeps one caller's short deadline from aborting the download for
	// every other caller sharing the flight. struct{}{} rather than nil so this
	// is not a nil-nil return.
	flightCh := r.downloads.DoChan(key, func() (any, error) {
		// Another caller in this flight may already have unpacked it.
		if unpackedCurrent(binPath, versionDir, expected) {
			r.cache.touch(versionDir)

			return struct{}{}, nil
		}

		dlCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadFlightTimeout)
		defer cancel()

		unpackErr := r.fetchAndUnpack(dlCtx, key, versionDir, expected)
		if unpackErr != nil {
			return struct{}{}, unpackErr
		}

		// Accounted only once the files are actually there, so a failed download
		// never makes the cache look larger than it is.
		r.cache.add(dlCtx, versionDir)

		return struct{}{}, nil
	})

	select {
	case <-ctx.Done():
		return fmt.Errorf("ensureBinary: %w", ctx.Err())
	case res := <-flightCh:
		if res.Err != nil {
			return fmt.Errorf("ensureBinary: %w", res.Err)
		}
	}

	return nil
}

// unpackedCurrent reports whether binPath is on disk and was unpacked from the
// archive the registry currently records.
//
// Without this a republished version never reached a replica that had already
// unpacked it: the entrypoint existed, so the new archive was never fetched,
// and that replica kept running the old build for as long as its cache kept
// it. Every replica owns its own volume, so nothing short of a check here
// would reach all of them.
//
// A stat error other than "not there" counts as present, as it always has:
// exec reports that better than a second download would. A plugin with no
// recorded checksum counts as current, having nothing to compare against.
//
// A directory without a marker does not, once a checksum is known. It used to:
// such directories were unpacked before markers existed, and the guess was that
// they came from the archive of the day. Nothing checked the guess, and it was
// wrong twice in practice — a replica upgraded from v1.1 kept serving the copy
// it had after the version was republished, and a compose stack bind-mounting a
// months-old build tree served that tree instead of the archive just published.
// Treating it as stale costs one download per version per replica, after which
// the marker is there.
func unpackedCurrent(binPath, versionDir, expected string) bool {
	_, statErr := os.Stat(binPath)
	if os.IsNotExist(statErr) {
		return false
	}

	if expected == "" {
		return true
	}

	recorded, err := os.ReadFile(filepath.Join(versionDir, checksumMarkerName))
	if err != nil {
		return false
	}

	return strings.TrimSpace(string(recorded)) == expected
}

// stagingDir returns the directory archives are downloaded into, creating it
// if needed. New sets tmpDir, but the invariant matters more than the
// constructor: an archive must never land in os.TempDir(), which on a
// container is the writable layer rather than the plugin volume.
func (r *Registry) stagingDir() (string, error) {
	dir := r.tmpDir
	if dir == "" {
		dir = filepath.Join(r.pluginsDir, tmpDirName)
	}

	err := os.MkdirAll(dir, dirPerm)
	if err != nil {
		return "", fmt.Errorf("creating the archive staging directory: %w", err)
	}

	return dir, nil
}

// fetchAndUnpack downloads the plugin archive, verifies its checksum, and
// unpacks it into versionDir.
func (r *Registry) fetchAndUnpack(ctx context.Context, key, versionDir, expectedSha256 string) error {
	stagingDir, err := r.stagingDir()
	if err != nil {
		return err
	}

	tmpArchive, err := os.CreateTemp(stagingDir, "plugin-archive-*.tgz")
	if err != nil {
		return fmt.Errorf("os.CreateTemp: %w", err)
	}
	tmpPath := tmpArchive.Name()
	_ = tmpArchive.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	downloadErr := r.storage.Download(ctx, key, tmpPath)
	if downloadErr != nil {
		return fmt.Errorf("%w: download %s: %w", core.ErrStorageUnavailable, key, downloadErr)
	}

	verifyErr := verifyChecksum(tmpPath, expectedSha256)
	if verifyErr != nil {
		return verifyErr
	}

	unpackErr := plugarchive.Unpack(tmpPath, versionDir)
	if unpackErr != nil {
		return fmt.Errorf("plugarchive.Unpack: %w", unpackErr)
	}

	if expectedSha256 == "" {
		return nil
	}

	// Best-effort: a directory without a marker counts as current, which is
	// exactly what these files are, so failing to write one costs at most a
	// stale copy surviving a later republish — not this request.
	markerErr := os.WriteFile(filepath.Join(versionDir, checksumMarkerName), []byte(expectedSha256+"\n"), markerPerm)
	if markerErr != nil {
		monitor.FromContext(ctx).Warn("failed to write plugin checksum marker", "path", versionDir, "error", markerErr)
	}

	return nil
}

// attachArchiveChecksum verifies that the plugin archive is in binary storage
// and returns the plugin config with the archive's sha256 recorded.
// Registration fails when the archive is absent, so a registered plugin always
// has its artifact.
//
// A sha256 already in the config is the caller's claim about which archive it
// means, and registration fails unless the stored object has that checksum.
// It used to be overwritten unread, and that is how a republished archive
// became 333 broken plugins: the archives were replaced, re-registration was
// skipped as "already exists", and each plugin kept the old checksum until a
// download refused the new file. A claim turns that into an error at publish
// time, for the one plugin at fault.
func (r *Registry) attachArchiveChecksum(
	ctx context.Context, group, name, version string, config json.RawMessage,
) (json.RawMessage, error) {
	var pCfg PluginConfig

	err := json.Unmarshal(config, &pCfg)
	if err != nil {
		return nil, fmt.Errorf("%w: json.Unmarshal config: %w", ErrInvalidConfig, err)
	}

	claimed := strings.ToLower(pCfg.Sha256)
	if claimed != "" && !isSha256Hex(claimed) {
		return nil, fmt.Errorf("%w: sha256 must be 64 hex characters, got %q", ErrInvalidConfig, pCfg.Sha256)
	}

	key := archiveKey(group, name, version)

	actual, err := r.archiveChecksum(ctx, key)
	if err != nil {
		return nil, err
	}

	if claimed != "" && claimed != actual {
		return nil, fmt.Errorf(
			"%w: %s in storage has sha256 %s, the request names %s; upload the archive again",
			core.ErrChecksumMismatch, key, actual, claimed,
		)
	}

	withChecksum, err := configWithChecksum(config, actual)
	if err != nil {
		return nil, fmt.Errorf("configWithChecksum: %w", err)
	}

	return withChecksum, nil
}

// archiveChecksum returns the sha256 of the archive under key.
//
// The uploader's record in the object metadata is used when there is one,
// which costs a HEAD request; otherwise the object is read through, which for
// a full catalogue is tens of gigabytes per registration run. Trusting the
// metadata loses nothing: whoever can set it can replace the object too, and
// every download is still verified against what is recorded here.
func (r *Registry) archiveChecksum(ctx context.Context, key string) (string, error) {
	info, exists, err := r.storage.Stat(ctx, key)
	if err != nil {
		return "", fmt.Errorf("%w: stat %s: %w", core.ErrStorageUnavailable, key, err)
	}

	if !exists {
		return "", fmt.Errorf("%w: %s (run `easyp-svc plugins publish` first)", core.ErrBinaryNotUploaded, key)
	}

	recorded := strings.ToLower(info.Sha256)
	if isSha256Hex(recorded) {
		return recorded, nil
	}

	reader, _, err := r.storage.Open(ctx, key)
	if err != nil {
		return "", fmt.Errorf("%w: open %s: %w", core.ErrStorageUnavailable, key, err)
	}
	defer func() { _ = reader.Close() }()

	hasher := sha256.New()

	_, err = io.Copy(hasher, reader)
	if err != nil {
		return "", fmt.Errorf("%w: read %s: %w", core.ErrStorageUnavailable, key, err)
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// isSha256Hex reports whether s is a lowercase hex-encoded sha256.
func isSha256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}

	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}
