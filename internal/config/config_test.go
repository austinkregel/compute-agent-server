package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "server-config.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoad_ValidMinimalConfig(t *testing.T) {
	p := writeTestConfig(t, `{
		"port": 8443,
		"authToken": "test-secret-token",
		"oidc": {
			"enabled": true,
			"issuer": "https://accounts.google.com",
			"clientId": "my-client-id",
			"clientSecret": "my-client-secret",
			"redirectUri": "https://example.com/auth/callback",
			"baseURL": "https://example.com"
		}
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Port != 8443 {
		t.Errorf("Port = %d, want 8443", cfg.Port)
	}
	if cfg.AuthToken != "test-secret-token" {
		t.Errorf("AuthToken = %q, want %q", cfg.AuthToken, "test-secret-token")
	}
	if !cfg.OIDC.Enabled {
		t.Error("OIDC.Enabled = false, want true")
	}
}

func TestLoad_AppliesDefaults(t *testing.T) {
	p := writeTestConfig(t, `{
		"port": 8443,
		"authToken": "secret",
		"oidc": {
			"enabled": true,
			"issuer": "https://accounts.google.com",
			"clientId": "id",
			"clientSecret": "secret",
			"redirectUri": "https://example.com/auth/callback",
			"baseURL": "https://example.com"
		}
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.PingIntervalSec != 30 {
		t.Errorf("PingIntervalSec = %d, want 30", cfg.PingIntervalSec)
	}
	if cfg.PongTimeoutSec != 60 {
		t.Errorf("PongTimeoutSec = %d, want 60", cfg.PongTimeoutSec)
	}
	if cfg.AgentAuthMaxSkewSec != 600 {
		t.Errorf("AgentAuthMaxSkewSec = %d, want 600", cfg.AgentAuthMaxSkewSec)
	}
	if cfg.LogFile == "" {
		t.Error("LogFile should have default value")
	}
	if len(cfg.ExecAllowedCommands) != len(DefaultExecAllowedCommands) {
		t.Errorf("ExecAllowedCommands = %v, want defaults", cfg.ExecAllowedCommands)
	}
	if cfg.DatabaseDSN != "sqlite://./data/app.db" {
		t.Errorf("DatabaseDSN = %q, want default sqlite DSN", cfg.DatabaseDSN)
	}
	if want := filepath.Join("data", "sms-encryption.key"); cfg.SMSEncryptionKeyFile != want {
		t.Errorf("SMSEncryptionKeyFile = %q, want %q", cfg.SMSEncryptionKeyFile, want)
	}
}

// The key defaults next to the database, not into the CWD: the container image
// mounts /app/data but not /app, so a key in the CWD was discarded on every
// container recreate while the database it decrypts survived.
func TestLoad_SMSKeyDefaultsBesideDatabase(t *testing.T) {
	t.Chdir(t.TempDir())

	cfg := Config{DatabaseDSN: "sqlite://./var/lib/app.db"}
	cfg.applyDefaults()

	if want := filepath.Join("var", "lib", "sms-encryption.key"); cfg.SMSEncryptionKeyFile != want {
		t.Errorf("SMSEncryptionKeyFile = %q, want %q", cfg.SMSEncryptionKeyFile, want)
	}
}

// An existing key in the old location still owns every row already in the
// database, so moving the default must not orphan it.
func TestLoad_SMSKeyPrefersExistingLegacyFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "sms-encryption.key"), []byte("existing"), 0o600); err != nil {
		t.Fatalf("write legacy key: %v", err)
	}

	cfg := Config{}
	cfg.applyDefaults()

	if cfg.SMSEncryptionKeyFile != "sms-encryption.key" {
		t.Errorf("SMSEncryptionKeyFile = %q, want the pre-existing legacy key", cfg.SMSEncryptionKeyFile)
	}
}

// An explicit path always wins over either default.
func TestLoad_SMSKeyExplicitPathWins(t *testing.T) {
	t.Chdir(t.TempDir())

	cfg := Config{SMSEncryptionKeyFile: "/etc/compute-agent-server/sms.key"}
	cfg.applyDefaults()

	if cfg.SMSEncryptionKeyFile != "/etc/compute-agent-server/sms.key" {
		t.Errorf("SMSEncryptionKeyFile = %q, want the explicitly configured path", cfg.SMSEncryptionKeyFile)
	}
}

func TestLoad_EnvOverrideDatabaseDSN(t *testing.T) {
	t.Setenv("DATABASE_DSN", "postgres://user:pass@localhost/db")
	t.Setenv("SMS_ENCRYPTION_KEY_FILE", "/etc/compute-agent-server/sms.key")

	p := writeTestConfig(t, `{"port": 8443, "authToken": "secret", "insecureAllowUnauthenticated": true}`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.DatabaseDSN != "postgres://user:pass@localhost/db" {
		t.Errorf("DatabaseDSN = %q, want env override", cfg.DatabaseDSN)
	}
	if cfg.SMSEncryptionKeyFile != "/etc/compute-agent-server/sms.key" {
		t.Errorf("SMSEncryptionKeyFile = %q, want env override", cfg.SMSEncryptionKeyFile)
	}
}

func TestLoad_ExecAllowlistEnvOverride(t *testing.T) {
	t.Setenv("EXEC_ALLOWED_COMMANDS", "git, ls ,  make")
	p := writeTestConfig(t, `{"port":8443,"authToken":"secret","insecureAllowUnauthenticated":true}`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := []string{"git", "ls", "make"}
	if len(cfg.ExecAllowedCommands) != len(want) {
		t.Fatalf("ExecAllowedCommands = %v, want %v", cfg.ExecAllowedCommands, want)
	}
	for i := range want {
		if cfg.ExecAllowedCommands[i] != want[i] {
			t.Errorf("ExecAllowedCommands[%d] = %q, want %q", i, cfg.ExecAllowedCommands[i], want[i])
		}
	}
}

func TestLoad_MissingPort(t *testing.T) {
	p := writeTestConfig(t, `{"authToken": "secret"}`)
	_, err := Load(p)
	if err == nil {
		t.Fatal("Load() should fail when port is missing")
	}
}

// Machines with a key of their own don't need a shared secret.
func TestLoad_AuthTokenIsOptional(t *testing.T) {
	for _, token := range []string{``, `, "authToken": ""`, `, "authToken": "  "`} {
		cfg, err := Load(writeTestConfig(t, `{"port": 8443, "insecureAllowUnauthenticated": true`+token+`}`))
		if err != nil {
			t.Fatalf("%s: %v", token, err)
		}
		if cfg.AuthToken != "" {
			t.Errorf("%s: AuthToken = %q; spaces would be a secret that anybody can guess", token, cfg.AuthToken)
		}
	}
}

func TestLoad_IdentityKeyFile(t *testing.T) {
	t.Chdir(t.TempDir())
	load := func(more string) string {
		t.Helper()
		cfg, err := Load(writeTestConfig(t, `{"port": 8443, "insecureAllowUnauthenticated": true`+more+`}`))
		if err != nil {
			t.Fatal(err)
		}
		return cfg.IdentityKeyFile
	}
	if got := load(``); got != filepath.Join("data", "server-identity.key") {
		t.Errorf("default = %q", got)
	}
	if got := load(`, "smsEncryptionKeyFile": "/keys/sms.key"`); got != "/keys/server-identity.key" {
		t.Errorf("beside the SMS key = %q", got)
	}
	if got := load(`, "identityKeyFile": "/keys/own.key"`); got != "/keys/own.key" {
		t.Errorf("configured = %q", got)
	}
	// A container loses its working directory with every upgrade.
	if err := os.WriteFile(legacySMSKeyPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := load(`, "databaseDsn": "sqlite:///var/lib/server/app.db"`); got != "/var/lib/server/server-identity.key" {
		t.Errorf("beside a legacy SMS key = %q", got)
	}
	t.Setenv("IDENTITY_KEY_FILE", " /env/own.key ")
	if got := load(``); got != "/env/own.key" {
		t.Errorf("from the environment = %q", got)
	}
}

func TestLoad_TrustedProxies(t *testing.T) {
	p := writeTestConfig(t, `{"port": 8443, "insecureAllowUnauthenticated": true, "trustedProxies": ["192.0.2.0/24"]}`)
	cfg, err := Load(p)
	if err != nil || len(cfg.TrustedProxies) != 1 || cfg.TrustedProxies[0] != "192.0.2.0/24" {
		t.Fatalf("%+v, %v", cfg, err)
	}
	t.Setenv("TRUSTED_PROXIES", "172.18.0.0/16, 2001:db8::/32")
	cfg, err = Load(p)
	if err != nil || strings.Join(cfg.TrustedProxies, " ") != "172.18.0.0/16 2001:db8::/32" {
		t.Fatalf("%+v, %v", cfg, err)
	}
	t.Setenv("TRUSTED_PROXIES", "0.0.0.0/0")
	if _, err = Load(p); err == nil || !strings.Contains(err.Error(), "trustedProxies") {
		t.Errorf("everybody is a proxy: %v", err)
	}
}

func TestLoad_InvalidJSON(t *testing.T) {
	p := writeTestConfig(t, `{not valid json}`)
	_, err := Load(p)
	if err == nil {
		t.Fatal("Load() should fail on invalid JSON")
	}
}

func TestLoad_MissingFile(t *testing.T) {
	_, err := Load("/nonexistent/path/config.json")
	if err == nil {
		t.Fatal("Load() should fail on missing file")
	}
}

// inEmptyDir runs the test where there is no server-config.json, with a complete
// configuration in the environment.
func inEmptyDir(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("SERVER_CONFIG_PATH", "")
	for key, value := range map[string]string{
		"PORT":               "8443",
		"AUTH_TOKEN":         "env-token",
		"OIDC_ENABLED":       "true",
		"OIDC_ISSUER":        "https://issuer.example.com",
		"OIDC_CLIENT_ID":     "id",
		"OIDC_CLIENT_SECRET": "secret",
		"OIDC_REDIRECT_URI":  "https://example.com/auth/callback",
		"OIDC_BASE_URL":      "https://example.com",
	} {
		t.Setenv(key, value)
	}
}

func TestLoad_WithoutFileUsesEnvironment(t *testing.T) {
	inEmptyDir(t)

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Port != 8443 || cfg.AuthToken != "env-token" || cfg.OIDC.ClientID != "id" {
		t.Errorf("Load() = %+v, want the values of the environment", cfg)
	}
	if cfg.PingIntervalSec != 30 {
		t.Errorf("PingIntervalSec = %d, want the default 30", cfg.PingIntervalSec)
	}
	if cfg.Source != "environment" {
		t.Errorf("Source = %q, want environment", cfg.Source)
	}
}

func TestLoad_WithoutFileStillValidates(t *testing.T) {
	for _, key := range []string{"PORT", "OIDC_ENABLED", "OIDC_CLIENT_SECRET"} {
		t.Run(key, func(t *testing.T) {
			inEmptyDir(t)
			t.Setenv(key, "")

			_, err := Load("")
			if err == nil {
				t.Fatalf("Load() succeeded without %s", key)
			}
			if !strings.Contains(err.Error(), "there is no server-config.json") {
				t.Errorf("error = %q, want it to say there is no config file", err)
			}
		})
	}
}

func TestLoad_ReadsDefaultFile(t *testing.T) {
	inEmptyDir(t)
	if err := os.WriteFile("server-config.json", []byte(`{"githubUser": "from-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.GithubUser != "from-file" || cfg.Source != "server-config.json" {
		t.Errorf("GithubUser = %q, Source = %q, want those of the file", cfg.GithubUser, cfg.Source)
	}
}

// Docker makes a directory of a bind mount whose source is missing.
func TestLoad_DefaultFileThatCannotBeRead(t *testing.T) {
	inEmptyDir(t)
	if err := os.Mkdir("server-config.json", 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(""); err == nil {
		t.Fatal("Load() ignored a server-config.json it could not read")
	}
}

func TestLoad_NamedFileHasToExist(t *testing.T) {
	inEmptyDir(t)
	if _, err := Load("typo.json"); err == nil {
		t.Error("Load() ignored a missing --config")
	}
	t.Setenv("SERVER_CONFIG_PATH", "typo.json")
	if _, err := Load(""); err == nil {
		t.Error("Load() ignored a missing SERVER_CONFIG_PATH")
	}
}

func TestLoad_PathWinsOverEnvironmentPath(t *testing.T) {
	inEmptyDir(t)
	t.Setenv("SERVER_CONFIG_PATH", writeTestConfig(t, `{"githubUser": "from-variable"}`))

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.GithubUser != "from-variable" {
		t.Errorf("GithubUser = %q, want SERVER_CONFIG_PATH's", cfg.GithubUser)
	}

	cfg, err = Load(writeTestConfig(t, `{"githubUser": "from-path"}`))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.GithubUser != "from-path" {
		t.Errorf("GithubUser = %q, want the given path's", cfg.GithubUser)
	}
}

func TestLoad_EnvOverrideAuthToken(t *testing.T) {
	t.Setenv("AUTH_TOKEN", "env-override-token")

	p := writeTestConfig(t, `{
		"port": 8443,
		"authToken": "original-token",
		"oidc": {
			"enabled": true,
			"issuer": "https://accounts.google.com",
			"clientId": "id",
			"clientSecret": "secret",
			"redirectUri": "https://example.com/auth/callback",
			"baseURL": "https://example.com"
		}
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AuthToken != "env-override-token" {
		t.Errorf("AuthToken = %q, want %q", cfg.AuthToken, "env-override-token")
	}
}

func TestLoad_EnvOverridePort(t *testing.T) {
	t.Setenv("PORT", "9999")

	p := writeTestConfig(t, `{
		"port": 8443,
		"authToken": "secret",
		"oidc": {
			"enabled": true,
			"issuer": "https://accounts.google.com",
			"clientId": "id",
			"clientSecret": "secret",
			"redirectUri": "https://example.com/auth/callback",
			"baseURL": "https://example.com"
		}
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Port != 9999 {
		t.Errorf("Port = %d, want 9999", cfg.Port)
	}
}

func TestLoad_EnvOverrideOIDC(t *testing.T) {
	t.Setenv("OIDC_ENABLED", "true")
	t.Setenv("OIDC_ISSUER", "https://env-issuer.example.com")
	t.Setenv("OIDC_CLIENT_ID", "env-client-id")
	t.Setenv("OIDC_CLIENT_SECRET", "env-client-secret")
	t.Setenv("OIDC_REDIRECT_URI", "https://env.example.com/auth/callback")
	t.Setenv("OIDC_BASE_URL", "https://env.example.com")

	p := writeTestConfig(t, `{
		"port": 8443,
		"authToken": "secret"
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !cfg.OIDC.Enabled {
		t.Error("OIDC.Enabled = false, want true from env")
	}
	if cfg.OIDC.Issuer != "https://env-issuer.example.com" {
		t.Errorf("OIDC.Issuer = %q, want env value", cfg.OIDC.Issuer)
	}
	if cfg.OIDC.ClientID != "env-client-id" {
		t.Errorf("OIDC.ClientID = %q, want env value", cfg.OIDC.ClientID)
	}
}

func TestLoad_EnvOverrideAgentAuthMaxSkew(t *testing.T) {
	t.Setenv("AGENT_AUTH_MAX_SKEW_SEC", "120")

	p := writeTestConfig(t, `{
		"port": 8443,
		"authToken": "secret",
		"oidc": {
			"enabled": true,
			"issuer": "https://accounts.google.com",
			"clientId": "id",
			"clientSecret": "secret",
			"redirectUri": "https://example.com/auth/callback",
			"baseURL": "https://example.com"
		}
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AgentAuthMaxSkewSec != 120 {
		t.Errorf("AgentAuthMaxSkewSec = %d, want 120", cfg.AgentAuthMaxSkewSec)
	}
}

func TestLoad_AgentAuthMaxSkewClamped(t *testing.T) {
	// Too low — should clamp to 600
	t.Setenv("AGENT_AUTH_MAX_SKEW_SEC", "5")

	p := writeTestConfig(t, `{
		"port": 8443,
		"authToken": "secret",
		"oidc": {
			"enabled": true,
			"issuer": "https://accounts.google.com",
			"clientId": "id",
			"clientSecret": "secret",
			"redirectUri": "https://example.com/auth/callback",
			"baseURL": "https://example.com"
		}
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AgentAuthMaxSkewSec != 600 {
		t.Errorf("AgentAuthMaxSkewSec = %d, want 600 (clamped)", cfg.AgentAuthMaxSkewSec)
	}
}

func TestLoad_ExplicitValues(t *testing.T) {
	p := writeTestConfig(t, `{
		"port": 9443,
		"authToken": "secret",
		"logFile": "/tmp/custom.log",
		"pingIntervalSec": 15,
		"pongTimeoutSec": 45,
		"agentAuthMaxSkewSec": 300,
		"githubUser": "testuser",
		"versionReleaseWebhookSecret": "webhook-secret",
		"serverUrl": "https://server.example.com",
		"oidc": {
			"enabled": true,
			"issuer": "https://accounts.google.com",
			"clientId": "id",
			"clientSecret": "secret",
			"redirectUri": "https://example.com/auth/callback",
			"baseURL": "https://example.com",
			"scopes": ["openid", "profile", "email"],
			"idTokenSigningAlg": "RS256",
			"clientAuthMethod": "client_secret_basic"
		},
		"dashboardAllowedOrigins": ["https://dashboard.example.com"]
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Port != 9443 {
		t.Errorf("Port = %d, want 9443", cfg.Port)
	}
	if cfg.LogFile != "/tmp/custom.log" {
		t.Errorf("LogFile = %q, want /tmp/custom.log", cfg.LogFile)
	}
	if cfg.PingIntervalSec != 15 {
		t.Errorf("PingIntervalSec = %d, want 15", cfg.PingIntervalSec)
	}
	if cfg.PongTimeoutSec != 45 {
		t.Errorf("PongTimeoutSec = %d, want 45", cfg.PongTimeoutSec)
	}
	if cfg.AgentAuthMaxSkewSec != 300 {
		t.Errorf("AgentAuthMaxSkewSec = %d, want 300", cfg.AgentAuthMaxSkewSec)
	}
	if cfg.GithubUser != "testuser" {
		t.Errorf("GithubUser = %q, want testuser", cfg.GithubUser)
	}
	if cfg.VersionReleaseWebhookSecret != "webhook-secret" {
		t.Errorf("VersionReleaseWebhookSecret = %q", cfg.VersionReleaseWebhookSecret)
	}
	if cfg.ServerURL != "https://server.example.com" {
		t.Errorf("ServerURL = %q", cfg.ServerURL)
	}
	if len(cfg.DashboardAllowedOrigins) != 1 || cfg.DashboardAllowedOrigins[0] != "https://dashboard.example.com" {
		t.Errorf("DashboardAllowedOrigins = %v", cfg.DashboardAllowedOrigins)
	}
	if len(cfg.OIDC.Scopes) != 3 {
		t.Errorf("OIDC.Scopes = %v, want 3 entries", cfg.OIDC.Scopes)
	}
}

func TestValidate_OIDCRequiredFields(t *testing.T) {
	tests := []struct {
		name string
		cfg  string
	}{
		{"missing issuer", `{"port":8443,"authToken":"s","oidc":{"enabled":true,"clientId":"id","clientSecret":"s","redirectUri":"https://x/auth/callback","baseURL":"https://x"}}`},
		{"missing clientId", `{"port":8443,"authToken":"s","oidc":{"enabled":true,"issuer":"https://x","clientSecret":"s","redirectUri":"https://x/auth/callback","baseURL":"https://x"}}`},
		{"missing clientSecret", `{"port":8443,"authToken":"s","oidc":{"enabled":true,"issuer":"https://x","clientId":"id","redirectUri":"https://x/auth/callback","baseURL":"https://x"}}`},
		{"missing redirectUri", `{"port":8443,"authToken":"s","oidc":{"enabled":true,"issuer":"https://x","clientId":"id","clientSecret":"s","baseURL":"https://x"}}`},
		{"missing baseURL", `{"port":8443,"authToken":"s","oidc":{"enabled":true,"issuer":"https://x","clientId":"id","clientSecret":"s","redirectUri":"https://x/auth/callback"}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := writeTestConfig(t, tt.cfg)
			_, err := Load(p)
			if err == nil {
				t.Fatal("Load() should fail with missing OIDC field")
			}
		})
	}
}

func TestLoad_Logging(t *testing.T) {
	p := writeTestConfig(t, `{
		"port": 8443,
		"authToken": "secret",
		"oidc": {
			"enabled": true,
			"issuer": "https://accounts.google.com",
			"clientId": "id",
			"clientSecret": "secret",
			"redirectUri": "https://example.com/auth/callback",
			"baseURL": "https://example.com"
		},
		"logging": {
			"file": "/var/log/server.log",
			"level": "debug"
		}
	}`)

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Logging.FilePath != "/var/log/server.log" {
		t.Errorf("Logging.FilePath = %q", cfg.Logging.FilePath)
	}
	if cfg.Logging.Level != "debug" {
		t.Errorf("Logging.Level = %q", cfg.Logging.Level)
	}
}

// Running with oidc.enabled false leaves the REST API and dashboard with no
// authentication middleware, so it must be an explicit choice.
func TestValidate_RefusesUnauthenticatedByDefault(t *testing.T) {
	p := writeTestConfig(t, `{"port":8443,"authToken":"secret"}`)
	if _, err := Load(p); err == nil {
		t.Fatal("Load() succeeded with OIDC disabled and no explicit opt-in; want refusal")
	}
}

func TestValidate_AllowsUnauthenticatedWhenOptedIn(t *testing.T) {
	p := writeTestConfig(t, `{"port":8443,"authToken":"secret","insecureAllowUnauthenticated":true}`)
	if _, err := Load(p); err != nil {
		t.Fatalf("Load() error with explicit opt-in = %v", err)
	}
}

func TestValidate_EnvCanOptIn(t *testing.T) {
	t.Setenv("INSECURE_ALLOW_UNAUTHENTICATED", "true")
	p := writeTestConfig(t, `{"port":8443,"authToken":"secret"}`)
	if _, err := Load(p); err != nil {
		t.Fatalf("Load() error with env opt-in = %v", err)
	}
}
