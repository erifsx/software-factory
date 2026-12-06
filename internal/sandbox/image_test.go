package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestDockerfileEmbedded(t *testing.T) {
	df := string(dockerfile)
	for _, want := range []string{"FROM node:22-bookworm-slim", "@anthropic-ai/claude-code", "@openai/codex", "opencode-ai", "tini"} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	for _, want := range []string{"ARG FACTORY_VERSION",
		"RUN GOBIN=/usr/local/bin GOFLAGS=-mod=mod go install github.com/erifsx/software-factory/cmd/factory@${FACTORY_VERSION}"} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	if strings.Index(df, "go install") < strings.Index(df, "ENV PATH=/usr/local/go/bin") {
		t.Error("factory is installed before Go is on PATH")
	}
	if strings.Contains(df, "ENTRYPOINT") {
		t.Error("Dockerfile must not set an ENTRYPOINT")
	}
	secret := regexp.MustCompile(`(?im)^\s*(ARG|ENV)\s+\w*(TOKEN|KEY)\w*\b`)
	if m := secret.FindString(df); m != "" {
		t.Errorf("Dockerfile declares a secret-like name: %q", m)
	}
}

func TestImageTagHashesDockerfileAndVersion(t *testing.T) {
	sum := sha256.Sum256(append(append([]byte{}, dockerfile...), FactoryVersion...))
	want := "factory-agent:1b-" + hex.EncodeToString(sum[:])[:12]
	if ImageTag != want {
		t.Fatalf("ImageTag %q, want %q", ImageTag, want)
	}
	if imageTag([]byte("FROM x\n"), "v0.1.0") == imageTag([]byte("FROM y\n"), "v0.1.0") ||
		imageTag([]byte("FROM x\n"), "v0.1.0") == imageTag([]byte("FROM x\n"), "v0.1.1") {
		t.Fatal("tag does not change with the Dockerfile and the factory version")
	}
}

// imageDocker writes a fake docker that logs each call; `image inspect`
// exits with inspectExit and `build` records its stdin.
func imageDocker(t *testing.T, inspectExit int) (bin, log, stdin string) {
	t.Helper()
	dir := t.TempDir()
	bin, log, stdin = filepath.Join(dir, "docker"), filepath.Join(dir, "log"), filepath.Join(dir, "stdin")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\n" +
		"case \"$1 $2\" in\n" +
		"  'image inspect') exit " + string(rune('0'+inspectExit)) + " ;;\n" +
		"esac\n" +
		"if [ \"$1\" = build ]; then cat > '" + stdin + "'; fi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log, stdin
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestEnsureImageSkips(t *testing.T) {
	bin, log, _ := imageDocker(t, 0)
	if err := EnsureImage(context.Background(), bin, false); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, log)
	if !strings.Contains(got, "image inspect "+ImageTag) || strings.Contains(got, "build") {
		t.Fatalf("calls:\n%s", got)
	}
}

func TestEnsureImageRebuild(t *testing.T) {
	bin, log, stdin := imageDocker(t, 0)
	if err := EnsureImage(context.Background(), bin, true); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, log); !strings.Contains(got, "build --build-arg FACTORY_VERSION="+FactoryVersion+" -t "+ImageTag+" -") {
		t.Fatalf("calls:\n%s", got)
	}
	if got := readFile(t, stdin); got != string(dockerfile) {
		t.Fatalf("stdin is not the Dockerfile (%d bytes)", len(got))
	}
}

func TestEnsureImageBuildsWhenMissing(t *testing.T) {
	bin, log, stdin := imageDocker(t, 1)
	if err := EnsureImage(context.Background(), bin, false); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, log); !strings.Contains(got, "build --build-arg FACTORY_VERSION="+FactoryVersion+" -t "+ImageTag+" -") {
		t.Fatalf("calls:\n%s", got)
	}
	if readFile(t, stdin) != string(dockerfile) {
		t.Fatal("stdin is not the Dockerfile")
	}
}

func TestEnsureImageBuildFailure(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat >/dev/null\necho boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := EnsureImage(context.Background(), bin, true)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}
