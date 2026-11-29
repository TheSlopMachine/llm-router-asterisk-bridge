package harness

import (
	"slices"
	"strings"
	"testing"
)

func TestChildEnvironmentKeepsOnlyTheAllowList(t *testing.T) {
	environment := ChildEnvironment([]string{
		"PATH=/bin", "OPENAI_API_KEY=key", "ANTHROPIC_API_KEY=key", "HTTPS_PROXY=http://gateway:3128", "NO_PROXY=gateway", "HOME=/home/bridge",
	}, "HOME=/data/accounts/a")
	joined := strings.Join(environment, "\n")
	for _, forbidden := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "HOME=/home/bridge"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("%s reached the CLI", forbidden)
		}
	}
	for _, required := range []string{"PATH=/bin", "HTTPS_PROXY=http://gateway:3128", "NO_PROXY=gateway,127.0.0.1,localhost", "HOME=/data/accounts/a"} {
		if !slices.Contains(environment, required) {
			t.Fatalf("missing %s: %v", required, environment)
		}
	}
}
