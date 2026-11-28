package claude

import (
	"slices"
	"strings"
	"testing"
)

func TestArgumentsDisableBuiltInTools(t *testing.T) {
	arguments := Options{Model: "opus", MCPConfig: "{}"}.Arguments()
	index := slices.Index(arguments, "--tools")
	if index < 0 || arguments[index+1] != "" {
		t.Fatalf("--tools must be empty: %v", arguments)
	}
	for _, required := range []string{"--restricted", "--strict-mcp-config", "--disable-slash-commands"} {
		if !slices.Contains(arguments, required) {
			t.Fatalf("missing %s: %v", required, arguments)
		}
	}
	allowed := slices.Index(arguments, "--allowedTools")
	if allowed < 0 || arguments[allowed+1] != "mcp__"+RelayServer {
		t.Fatalf("only relay tools may be allowed: %v", arguments)
	}
}

func TestArgumentsResumeInAFork(t *testing.T) {
	arguments := Options{Model: "opus", Resume: "session", ResumeAt: "uuid"}.Arguments()
	joined := strings.Join(arguments, " ")
	if !strings.Contains(joined, "--resume session --fork-session --resume-session-at uuid") {
		t.Fatalf("resume arguments: %v", arguments)
	}
}

func TestEnvironmentDropsOtherCredentials(t *testing.T) {
	environment := Options{ConfigDir: "/data/accounts/a"}.Environment([]string{
		"ANTHROPIC_API_KEY=key", "CLAUDE_CODE_OAUTH_TOKEN=token", "CLAUDE_CODE_USE_BEDROCK=1", "PATH=/bin", "NO_PROXY=gateway",
	})
	joined := strings.Join(environment, "\n")
	for _, forbidden := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("%s reached the process", forbidden)
		}
	}
	if !slices.Contains(environment, "CLAUDE_CONFIG_DIR=/data/accounts/a") || !slices.Contains(environment, "NO_PROXY=gateway,127.0.0.1,localhost") {
		t.Fatalf("environment: %v", environment)
	}
}

func TestEnvironmentLimitsNonessentialTraffic(t *testing.T) {
	const flag = "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1"
	if !slices.Contains(Options{}.Environment(nil), flag) {
		t.Fatal("conversations must run without nonessential traffic")
	}
	if slices.Contains(Options{NonessentialTraffic: true}.Environment([]string{flag}), flag) {
		t.Fatal("the model list needs nonessential traffic")
	}
}
