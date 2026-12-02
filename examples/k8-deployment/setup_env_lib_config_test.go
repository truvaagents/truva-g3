package k8deployment_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupEnvLibraryCapturesOpenRouterConfiguration(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}

	tempDir := t.TempDir()
	envFile := filepath.Join(tempDir, ".env")
	if err := os.WriteFile(envFile, []byte(strings.Join([]string{
		"OPENROUTER_BASE_URL=https://openrouter.example/v1",
		"TRUVAG3_OPENROUTER_MODEL_DEFAULT=openrouter/auto",
		"TRUVAG3_AI_SSE_EVENT_MAX_BYTES=2097152",
		"TRUVAG3_AI_RETRY_DELAY=250ms",
		"TRUVAG3_SCHEDULE_RECEIVER_TOKEN=fixture-token",
		"TRUVAG3_SETUP_AI_PROVIDER=together",
		"TRUVAG3_EMBEDDING_API_KEY=embedding-fixture",
		"OPENROUTER_API_KEY=must-not-enter-configmap",
		"TRUVAG3_REDIS_PASSWORD=data-node-fixture",
		"TRUVAG3_REDIS_USERNAME=data-user-fixture",
		"TRUVAG3_REDIS_SENTINEL_PASSWORD=sentinel-password-fixture",
		"TRUVAG3_REDIS_SENTINEL_USERNAME=sentinel-user-fixture",
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	command := exec.Command("bash", "-c", `
set -e
source "$1"
capture="$2"
env_file="$3"

kubectl() {
    printf '%s\n' "$*" >> "$capture"
    if [[ "$1" == "create" ]]; then
        printf 'apiVersion: v1\nkind: ConfigMap\n'
    else
        cat >/dev/null
    fi
}

source "$env_file"
export OPENROUTER_API_KEY="test-openrouter-key"
unset TRUVAG3_SETUP_AI_PROVIDER
truvag3_create_secret "test-provider-keys" "test-namespace" \
    TRUVAG3_EMBEDDING_API_KEY TRUVAG3_REDIS_USERNAME TRUVAG3_REDIS_PASSWORD \
    TRUVAG3_REDIS_SENTINEL_USERNAME TRUVAG3_REDIS_SENTINEL_PASSWORD TRUVAG3_SCHEDULE_RECEIVER_TOKEN
truvag3_create_configmap "test-provider-config" "test-namespace" "$env_file" \
    TRUVAG3_REDIS_PASSWORD TRUVAG3_SCHEDULE_RECEIVER_TOKEN
`, "setup-env-contract", skillSetupLibraryPath(t), filepath.Join(tempDir, "kubectl.log"), envFile)
	command.Env = []string{"PATH=" + os.Getenv("PATH")}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("exercise setup environment library: %v\n%s", err, output)
	}

	capturedBytes, err := os.ReadFile(filepath.Join(tempDir, "kubectl.log"))
	if err != nil {
		t.Fatal(err)
	}
	captured := string(capturedBytes)
	var configArgs, secretArgs string
	for _, line := range strings.Split(captured, "\n") {
		if strings.HasPrefix(line, "create configmap ") {
			configArgs = line
		}
		if strings.HasPrefix(line, "create secret ") {
			secretArgs = line
		}
	}
	for _, secret := range []string{"embedding-fixture", "data-node-fixture", "data-user-fixture", "sentinel-password-fixture", "sentinel-user-fixture"} {
		if !strings.Contains(secretArgs, secret) || strings.Contains(configArgs, secret) || strings.Contains(string(output), secret) {
			t.Error("credential must reach only the Secret and remain absent from setup output")
		}
	}
	const receiverToken = "--from-literal=TRUVAG3_SCHEDULE_RECEIVER_TOKEN=fixture-token"
	if !strings.Contains(secretArgs, receiverToken) || strings.Count(captured, "fixture-token") != 1 || strings.Contains(string(output), "fixture-token") {
		t.Fatal("scheduler token must appear only in the Secret command")
	}
	for _, expected := range []string{
		"--from-literal=OPENROUTER_API_KEY=test-openrouter-key",
		"--from-literal=OPENROUTER_BASE_URL=https://openrouter.example/v1",
		"--from-literal=TRUVAG3_OPENROUTER_MODEL_DEFAULT=openrouter/auto",
		"--from-literal=TRUVAG3_AI_SSE_EVENT_MAX_BYTES=2097152",
		"--from-literal=TRUVAG3_AI_RETRY_DELAY=250ms",
	} {
		if !strings.Contains(captured, expected) {
			t.Errorf("generated Kubernetes resources do not contain %q\n%s", expected, captured)
		}
	}
	if strings.Contains(captured, "OPENROUTER_API_KEY=must-not-enter-configmap") {
		t.Errorf("OpenRouter API key from .env leaked into ConfigMap arguments\n%s", captured)
	}
	if strings.Contains(captured, "TRUVAG3_SETUP_AI_PROVIDER") {
		t.Errorf("setup-only provider selector leaked into runtime ConfigMap arguments\n%s", captured)
	}
}

func TestSetupEnvLibraryCanIsolateOneAIProvider(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}

	tempDir := t.TempDir()
	command := exec.Command("bash", "-c", `
set -e
source "$1"
capture="$2"

kubectl() {
    printf '%s\n' "$*" >> "$capture"
    if [[ "$1" == "create" ]]; then
        printf 'apiVersion: v1\nkind: Secret\n'
    else
        cat >/dev/null
    fi
}

export OPENROUTER_API_KEY="test-openrouter-key"
export TOGETHER_API_KEY="test-together-key"
export TRUVAG3_SETUP_AI_PROVIDER="together"
export TRUVAG3_EMBEDDING_API_KEY="independent-embedding-fixture"
truvag3_create_secret "test-provider-keys" "test-namespace" TRUVAG3_EMBEDDING_API_KEY
`, "setup-env-provider-isolation", skillSetupLibraryPath(t), filepath.Join(tempDir, "kubectl.log"))
	command.Env = []string{"PATH=" + os.Getenv("PATH")}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("exercise setup provider isolation: %v\n%s", err, output)
	}

	capturedBytes, err := os.ReadFile(filepath.Join(tempDir, "kubectl.log"))
	if err != nil {
		t.Fatal(err)
	}
	captured := string(capturedBytes)
	if !strings.Contains(captured, "--from-literal=TOGETHER_API_KEY=test-together-key") {
		t.Errorf("generated Kubernetes Secret omitted selected Together key\n%s", captured)
	}
	if !strings.Contains(captured, "--from-literal=TRUVAG3_EMBEDDING_API_KEY=independent-embedding-fixture") || strings.Contains(string(output), "independent-embedding-fixture") {
		t.Error("selected chat provider lost or exposed separate embedding credential")
	}
	if strings.Contains(captured, "OPENROUTER_API_KEY") {
		t.Errorf("generated Kubernetes Secret included unselected OpenRouter key\n%s", captured)
	}
}
