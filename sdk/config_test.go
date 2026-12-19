package sdk

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/pluginpb"

	generator "github.com/easyp-tech/service/api/easyp/generator/v1"
)

type deadlineCapturingGenerator struct {
	generator.GeneratorAPIClient

	remaining time.Duration
	hasLimit  bool
}

func (g *deadlineCapturingGenerator) GenerateCode(
	ctx context.Context, _ *generator.GenerateCodeRequest, _ ...grpc.CallOption,
) (*generator.GenerateCodeResponse, error) {
	if deadline, ok := ctx.Deadline(); ok {
		g.hasLimit = true
		g.remaining = time.Until(deadline)
	}

	return &generator.GenerateCodeResponse{
		CodeGeneratorResponse: &pluginpb.CodeGeneratorResponse{},
	}, nil
}

func TestDefaultGenerateCodeTimeoutMatchesServer(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	require.Equal(t, 120*time.Second, cfg.generateCodeTimeout)

	fake := &deadlineCapturingGenerator{}
	client := &Client{genClient: fake, cfg: cfg}

	_, err := client.GenerateCode(t.Context(), "easyp/validate:v0.2.0", &pluginpb.CodeGeneratorRequest{})
	require.NoError(t, err)
	require.True(t, fake.hasLimit)
	require.Greater(t, fake.remaining, 110*time.Second)
	require.LessOrEqual(t, fake.remaining, 120*time.Second)
}

func TestWithGenerateCodeTimeoutOverridesDefault(t *testing.T) {
	t.Parallel()

	cfg := defaultConfig()
	WithGenerateCodeTimeout(45 * time.Second).apply(cfg)
	require.Equal(t, 45*time.Second, cfg.generateCodeTimeout)
}
