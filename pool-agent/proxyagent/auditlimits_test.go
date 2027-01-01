package proxyagent

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/proxy"
)

func TestUnsetAuditLimitsLeavesTheProxyDefaults(t *testing.T) {
	for _, name := range []string{EnvAuditMaxSize, EnvAuditMaxPercent, EnvAuditBodyHead, EnvAuditMaxSandboxSize} {
		t.Setenv(name, "")
	}
	cfg := proxy.DefaultConfig().Recording
	if err := ConfigureAuditLimits(&cfg); err != nil {
		t.Fatalf("ConfigureAuditLimits() error = %v", err)
	}
	if cfg.MaxSpoolBytes != proxy.DefaultMaxSpoolBytes || cfg.MaxSpoolPercent != proxy.DefaultMaxSpoolPercent || cfg.BodyHeadBytes != proxy.DefaultBodyHeadBytes {
		t.Fatalf("budget = %d bytes, %v%%, head %d; want the proxy defaults", cfg.MaxSpoolBytes, cfg.MaxSpoolPercent, cfg.BodyHeadBytes)
	}
	if cfg.MaxClientBytes != nil {
		t.Fatalf("sandbox bound = %d, want it left to the proxy", *cfg.MaxClientBytes)
	}
}

func TestAuditLimitsReadsTheEnvironment(t *testing.T) {
	t.Setenv(EnvAuditMaxSize, "20GiB")
	t.Setenv(EnvAuditMaxPercent, "10%")
	t.Setenv(EnvAuditBodyHead, "1MiB")
	t.Setenv(EnvAuditMaxSandboxSize, "512MiB")
	cfg := proxy.DefaultConfig().Recording
	if err := ConfigureAuditLimits(&cfg); err != nil {
		t.Fatalf("ConfigureAuditLimits() error = %v", err)
	}
	if cfg.MaxSpoolBytes != 20<<30 || cfg.MaxSpoolPercent != 10 || cfg.BodyHeadBytes != 1<<20 {
		t.Fatalf("budget = %d bytes, %v%%, head %d", cfg.MaxSpoolBytes, cfg.MaxSpoolPercent, cfg.BodyHeadBytes)
	}
	if cfg.MaxClientBytes == nil || *cfg.MaxClientBytes != 512<<20 {
		t.Fatalf("sandbox bound = %v, want 512 MiB", cfg.MaxClientBytes)
	}
}

// An explicit zero is not unset: it drops that term from the budget, and turns
// the sandbox bound off.
func TestZeroDropsABudgetTerm(t *testing.T) {
	t.Setenv(EnvAuditMaxSize, "0")
	t.Setenv(EnvAuditMaxPercent, "")
	t.Setenv(EnvAuditBodyHead, "")
	t.Setenv(EnvAuditMaxSandboxSize, "0")
	cfg := proxy.DefaultConfig().Recording
	if err := ConfigureAuditLimits(&cfg); err != nil {
		t.Fatalf("ConfigureAuditLimits() error = %v", err)
	}
	if cfg.MaxSpoolBytes != 0 || cfg.MaxSpoolPercent != proxy.DefaultMaxSpoolPercent {
		t.Fatalf("budget = %d bytes, %v%%; want the ceiling dropped and the percentage kept", cfg.MaxSpoolBytes, cfg.MaxSpoolPercent)
	}
	if cfg.MaxClientBytes == nil || *cfg.MaxClientBytes != 0 {
		t.Fatalf("sandbox bound = %v, want 0", cfg.MaxClientBytes)
	}
}

func TestBadAuditLimitsIsLoud(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{EnvAuditMaxSize, "lots"},
		{EnvAuditMaxSize, "-1GiB"},
		{EnvAuditMaxPercent, "101"},
		{EnvAuditMaxPercent, "-5%"},
		{EnvAuditMaxPercent, "five"},
		{EnvAuditBodyHead, "0"},
		{EnvAuditMaxSandboxSize, "lots"},
		{EnvAuditMaxSandboxSize, "-1"},
	} {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			cfg := proxy.DefaultConfig().Recording
			if err := ConfigureAuditLimits(&cfg); err == nil {
				t.Fatalf("ConfigureAuditLimits() accepted %s=%q", tc.name, tc.value)
			}
		})
	}
}

// A provider instance's configuration is refused when it is written, not when
// a pool first starts with it.
func TestAuditLimitsValidatesWhenRead(t *testing.T) {
	var budget AuditLimits
	if err := json.Unmarshal([]byte(`{"proxyAuditMaxSize":"50GiB","proxyAuditMaxPercent":"5%","proxyAuditBodyHead":"64KiB","proxyAuditMaxSandboxSize":"0"}`), &budget); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	env := map[string]string{}
	budget.SetAuditLimitsEnv(env)
	if env[EnvAuditMaxSize] != "50GiB" || env[EnvAuditMaxPercent] != "5%" || env[EnvAuditBodyHead] != "64KiB" || env[EnvAuditMaxSandboxSize] != "0" {
		t.Fatalf("env = %v, want each value passed through as written", env)
	}
	for _, data := range []string{`{"proxyAuditMaxSize":"lots"}`, `{"proxyAuditMaxSandboxSize":"-1"}`, `{"proxyAuditMaxPercent":"150"}`, `{"proxyAuditBodyHead":7}`, `{"proxyAuditBodyHead":"0"}`, `{"proxyAuditBodyHead":"0KiB"}`} {
		if err := json.Unmarshal([]byte(data), &budget); err == nil {
			t.Fatalf("Unmarshal(%s) accepted it", data)
		}
	}
}

// Every audit setting the server puts on the pool reaches the proxy unit, which
// starts with none of the agent's environment.
func TestTheProxyUnitIsGivenEveryAuditSetting(t *testing.T) {
	env := map[string]string{EnvAuditRetention: "72h"}
	AuditLimits{MaxSize: "50GiB", MaxPercent: "5%", BodyHead: "64KiB", MaxSandboxSize: "0"}.SetAuditLimitsEnv(env)
	if len(env) != len(auditEnvVarNames) {
		t.Fatalf("%d settings, %d forwarded", len(env), len(auditEnvVarNames))
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
	content := unitEnvironment("/host", "", testProjectID, testPoolID, "", false)
	for name, value := range env {
		if want := name + "=" + strconv.Quote(value) + "\n"; !strings.Contains(content, want) {
			t.Errorf("the unit's environment has no %q:\n%s", want, content)
		}
	}
}
