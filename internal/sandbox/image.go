package sandbox

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os/exec"
	"strings"
)

// ImageTag is the tag of the agent image built from the embedded Dockerfile.
const ImageTag = "factory-agent:1b"

//go:embed image/Dockerfile
var dockerfile []byte

// EnsureImage builds ImageTag from the embedded Dockerfile (passed on stdin,
// so there is no build context) unless the image exists and rebuild is false.
// docker is the binary to run; "docker" when empty.
func EnsureImage(ctx context.Context, docker string, rebuild bool) error {
	if docker == "" {
		docker = "docker"
	}
	if !rebuild && exec.CommandContext(ctx, docker, "image", "inspect", ImageTag).Run() == nil {
		return nil
	}
	cmd := exec.CommandContext(ctx, docker, "build", "-t", ImageTag, "-")
	cmd.Stdin = bytes.NewReader(dockerfile)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sandbox: docker build %s: %w\n%s", ImageTag, err, tail(out.String(), 2000))
	}
	return nil
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}
