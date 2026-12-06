package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
)

// FactoryVersion is the factory release baked into the agent image, so the
// repo's Claude Code hooks (which run `factory frame check`) work inside the
// container. It must be a published tag of the module.
const FactoryVersion = "v0.1.0"

//go:embed image/Dockerfile
var dockerfile []byte

// ImageTag is the tag of the agent image built from the embedded Dockerfile:
// factory-agent:1b-<first 12 hex of sha256(Dockerfile + FactoryVersion)>, so
// any edit to either forces a rebuild.
var ImageTag = imageTag(dockerfile, FactoryVersion)

func imageTag(df []byte, version string) string {
	h := sha256.New()
	h.Write(df)
	h.Write([]byte(version))
	return "factory-agent:1b-" + hex.EncodeToString(h.Sum(nil))[:12]
}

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
	cmd := exec.CommandContext(ctx, docker, "build", "--build-arg", "FACTORY_VERSION="+FactoryVersion, "-t", ImageTag, "-")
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
