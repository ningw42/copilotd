// Package config loads and validates copilotd's runtime configuration.
//
// Configuration is split by operational subcommand. Serve and login each own an
// independent flag set containing the same five common operational flags plus
// their command-specific flags. Usage has only its isolated report-client
// descriptors. Env lookup is injected so precedence and
// validation stay pure and table-testable. Precedence is flags > env > TOML file
// > default.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/peterbourgon/ff/v4"
)

// Defaults for every configurable value. The bind default is loopback so this
// credential-handling proxy is not network-exposed until an operator opts in.
const (
	defaultAddr            = "127.0.0.1:8080"
	defaultLogLevel        = "info"
	defaultLogFormat       = "text"
	defaultShutdownTimeout = 10 * time.Second

	// The timeout defaults separately bound buffered response completion, stream
	// silence, individual downstream writes, and time-to-first-byte. The
	// request and opt-in buffered-response caps (32 MiB each) are generous enough
	// for multi-image base64 while guarding against pathological bodies.
	//
	// Timeouts are written in seconds and refresh intervals in hours, matching
	// the durationUnit each row declares below so a constant, its --help default,
	// and its CONFIGURATION.md row all read alike. Overrides still accept any Go
	// duration form.
	defaultOutboundTimeout                             = 600 * time.Second
	defaultStreamIdleTimeout                           = 600 * time.Second
	defaultStreamKeepaliveInterval                     = 15 * time.Second
	defaultWriteTimeout                                = 90 * time.Second
	defaultResponseHeaderTimeout                       = 600 * time.Second
	defaultWebSocketHandshakeTimeout                   = 10 * time.Second
	defaultMaxRequestBytes                             = 33554432
	defaultMaxBufferedResponseBytes                    = 33554432
	defaultAnthropicCatalogModelIDNormalizationEnabled = false
	defaultShimNopEnabled                              = false
	defaultShimResponsesItemIDStabilizerEnabled        = false
	defaultShimModelOverrideEnabled                    = false
	defaultShimUsageMeterEnabled                       = false
	defaultUsagePricingRefreshInterval                 = 24 * time.Hour
	defaultShimHookOverrunThreshold                    = time.Second
	defaultCodexCatalogEnabled                         = false
	defaultCodexAutoReviewModel                        = ""
	defaultCodexOverrideLimits                         = false
	defaultCodexCatalogRefreshInterval                 = 24 * time.Hour

	// defaultStartupMintRetries bounds the transient-failure retries of the boot
	// warm-up mint (total attempts = 1 + N); auth-class failures short-circuit.
	defaultStartupMintRetries = 3

	// Impersonation defaults present copilotd to Copilot as the VS Code Copilot
	// client so upstream client/user-agent allowlist checks pass. The two bare
	// versions are fallbacks for runtime discovery; internal/impersonation derives
	// the exact header values from them. The discovery interval controls the
	// runtime orchestration and zero disables discovery.
	defaultCopilotIntegrationID         = "vscode-chat"
	defaultVSCodeVersionFallback        = "1.148.0"
	defaultPluginVersionFallback        = "0.48.1"
	defaultGithubAPIVersion             = "2025-04-01"
	defaultImpersonationRefreshInterval = 24 * time.Hour

	// Device-flow defaults for `copilotd login` (§9.3). The client id is the
	// public VS Code Copilot OAuth app; it is overridable so a GitHub Enterprise
	// Server deployment can point login at its own OAuth app.
	defaultGithubClientID = "Iv1.b507a08c87ecfe98"
	defaultGithubScope    = "read:user"

	// envPrefix is prepended (with an underscore) to the upper-cased flag name
	// to form the environment variable, e.g. --log-level -> COPILOTD_LOG_LEVEL.
	envPrefix = "COPILOTD"
)

var (
	validLogLevels  = []string{"debug", "info", "warn", "error"}
	validLogFormats = []string{"text", "json"}
)

// ServeConfig is the resolved, validated configuration for `copilotd serve`. It
// carries the common operational fields (logging, config-selected values, and
// the GitHub OAuth token file path) plus serve-specific settings.
type ServeConfig struct {
	Addr            string
	LogLevel        string
	LogFormat       string
	LogFile         string // empty = stderr
	ShutdownTimeout time.Duration

	// GithubOAuthTokenFile is the path to the raw GitHub OAuth token file serve
	// resolves the token from when no inline token is supplied. It is a path, not
	// the secret itself, so it is safe to log.
	GithubOAuthTokenFile string

	// APIKey is the required inbound secret clients present (Authorization: Bearer
	// or x-api-key). It is a secret — omitted from LogValue (redaction by
	// construction) and validated non-empty so serve fails fast before binding.
	APIKey string

	// OutboundTimeout is the total backstop for a buffered upstream response.
	OutboundTimeout time.Duration

	// StreamIdleTimeout bounds genuine upstream silence on a streaming response.
	StreamIdleTimeout time.Duration

	// StreamKeepaliveInterval bounds an idle gap before an OpenAI keepalive.
	StreamKeepaliveInterval time.Duration

	// WriteTimeout bounds each individual downstream write.
	WriteTimeout time.Duration

	// ResponseHeaderTimeout bounds the wait for upstream response headers.
	ResponseHeaderTimeout time.Duration

	// WebSocketHandshakeTimeout bounds the upstream WebSocket dial only.
	WebSocketHandshakeTimeout time.Duration

	// MaxRequestBytes caps an inbound request body; an over-limit body yields 413.
	MaxRequestBytes int64

	// MaxBufferedResponseBytes caps an upstream response only when a buffered
	// response shim is active; an over-limit body yields 502 before commit.
	MaxBufferedResponseBytes int64

	// AnthropicCatalogModelIDNormalizationEnabled controls the opt-in rewrite of
	// dots in Anthropic-vendored Claude model IDs to hyphens.
	AnthropicCatalogModelIDNormalizationEnabled bool

	// ShimNopEnabled controls the canonical no-op shim. It is disabled by
	// default, like the shim-defined default in the canonical registry.
	ShimNopEnabled bool

	// ShimResponsesItemIDStabilizerEnabled controls the opt-in OpenAI Responses
	// item-id stabilizer shim. It is disabled by default.
	ShimResponsesItemIDStabilizerEnabled bool

	// ShimModelOverrideEnabled controls the opt-in, request-only Model override
	// Shim. ModelOverrides is its exact source-to-target model ID map. The map is
	// validated even while the Shim is disabled; an empty map changes nothing.
	ShimModelOverrideEnabled bool
	ModelOverrides           map[string]string

	// ResponsesChatModels opts exact model IDs into HTTP Responses translation.
	ResponsesChatModels string

	// ShimUsageMeterEnabled controls the opt-in Usage meter Shim. UsageDBPath is
	// its private local SQLite destination. Both settings are serve-only.
	ShimUsageMeterEnabled bool
	UsageDBPath           string

	// UsagePricingRefreshInterval controls best-effort refresh of the models.dev
	// pricing cached value. Zero pins the embedded floor.
	UsagePricingRefreshInterval time.Duration

	// ShimHookOverrunThreshold is the global duration after which an executing
	// post-commit shim hook is reported. Zero disables monitoring.
	ShimHookOverrunThreshold time.Duration

	// The Codex settings control the opt-in client-shaped Codex catalog and its
	// overlays. They are non-secret and remain valid but inert while the catalog
	// is disabled.
	CodexCatalogEnabled           bool
	CodexCatalogModelAliases      map[string]string
	CodexAutoReviewModel          string
	CodexAutoReviewModelOverrides map[string]string
	CodexOverrideLimits           bool

	// CodexCatalogRefreshInterval controls best-effort refresh of Codex's
	// models.json cached value. Zero pins the embedded floor.
	CodexCatalogRefreshInterval time.Duration

	// GithubOAuthToken is the inline GitHub OAuth token; when present it takes
	// precedence over the GitHub OAuth token file (identity.ResolveOAuthToken). It
	// is a secret — omitted from LogValue (redaction by construction).
	GithubOAuthToken string

	// StartupMintRetries bounds the transient-failure retries of the startup mint
	// (total attempts = 1 + N). Auth-class failures short-circuit regardless.
	StartupMintRetries int

	// The impersonation fallbacks and static identifiers (§6.7). Non-secret;
	// logged normally. Runtime discovery replaces the bare-version fallbacks when
	// it succeeds, re-running on ImpersonationRefreshInterval; zero disables it.
	VSCodeVersionFallback        string
	PluginVersionFallback        string
	CopilotIntegrationID         string
	GithubAPIVersion             string
	ImpersonationRefreshInterval time.Duration
}

// LogValue implements slog.LogValuer. A read-only descriptor view rebuilt from
// the shared declaration emits non-secret fields only, so APIKey and the inline
// GitHub OAuth token are redacted by construction.
func (c ServeConfig) LogValue() slog.Value {
	specs, _ := serveSpecs()
	attrs := appendSpecLogAttrs(make([]slog.Attr, 0, len(specs)), specs, &c)
	return slog.GroupValue(attrs...)
}

func appendSpecLogAttrs[C any](attrs []slog.Attr, specs []spec[C], target *C) []slog.Attr {
	for _, s := range specs {
		if attr, include := s.logAttr(target); include {
			attrs = append(attrs, attr)
		}
	}
	return attrs
}

// ResponsesChatModelIDs is the startup allowlist shared by inference and the
// Codex picker. Consumers treat the returned set as read-only.
func (c ServeConfig) ResponsesChatModelIDs() map[string]bool {
	var ids map[string]bool
	for part := range strings.SplitSeq(c.ResponsesChatModels, ",") {
		if id := strings.TrimSpace(part); id != "" {
			if ids == nil {
				ids = make(map[string]bool)
			}
			ids[id] = true
		}
	}
	return ids
}

func formatStringMap(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	pairs := make([]string, 0, len(keys))
	for _, key := range keys {
		pairs = append(pairs, key+"="+values[key])
	}
	return strings.Join(pairs, ",")
}

// commonTargets supplies command-local accessors for the shared operational
// settings while preserving the flat ServeConfig and LoginConfig layouts.
type commonTargets[C any] struct {
	logLevel, logFormat, logFile, githubOAuthTokenFile func(*C) *string
}

// commonFields declares the five shared rows in their help-mandated order:
// log-level, log-format, log-file, config, github-oauth-token-file. The config
// path row is registration-only because it selects the file resolved below.
func commonFields[C any](targets commonTargets[C]) ([]spec[C], *configPathField[C]) {
	configPath := &configPathField[C]{}
	return []spec[C]{
		stringField("log-level", defaultLogLevel, targets.logLevel, oneOf(validLogLevels), "log level: debug|info|warn|error"),
		stringField("log-format", defaultLogFormat, targets.logFormat, oneOf(validLogFormats), "log format: text|json"),
		stringField("log-file", "", targets.logFile, nil, "log file path (empty = stderr)"),
		configPath,
		stringField("github-oauth-token-file", defaultOAuthTokenFile(), targets.githubOAuthTokenFile, nil, "path to the raw GitHub OAuth token file"),
	}, configPath
}

type stringMapFlagValue struct {
	stored *map[string]string
	parse  func(string) (map[string]string, error)
}

func (v *stringMapFlagValue) String() string {
	if v == nil || v.stored == nil {
		return ""
	}
	return formatStringMap(*v.stored)
}

func (v *stringMapFlagValue) Set(raw string) error {
	parsed, err := v.parse(raw)
	if err != nil {
		return err
	}
	*v.stored = parsed
	return nil
}

func stringMapField(name string, get func(*ServeConfig) *map[string]string, parse func(string) (map[string]string, error), usage string) spec[ServeConfig] {
	return &field[ServeConfig, map[string]string]{
		name:  name,
		usage: usage,
		get:   get,
		parse: parse,
		reg: func(fs *ff.FlagSet, name string, def map[string]string, usage string) *map[string]string {
			stored := def
			if _, err := fs.AddFlag(ff.FlagConfig{
				LongName:    name,
				Usage:       usage,
				Value:       &stringMapFlagValue{stored: &stored, parse: parse},
				Placeholder: "STRING",
			}); err != nil {
				panic(err)
			}
			return &stored
		},
		logf: func(key string, value map[string]string) slog.Attr {
			return slog.String(key, formatStringMap(value))
		},
	}
}

// serveSpecs declares every serve setting once, in registration order. Each
// registered handle retains one instance for resolution; LogValue creates a
// read-only view from this same declaration. The common rows remain first in
// their help-mandated order.
func serveSpecs() ([]spec[ServeConfig], *configPathField[ServeConfig]) {
	common, configPath := commonFields(commonTargets[ServeConfig]{
		logLevel:             func(c *ServeConfig) *string { return &c.LogLevel },
		logFormat:            func(c *ServeConfig) *string { return &c.LogFormat },
		logFile:              func(c *ServeConfig) *string { return &c.LogFile },
		githubOAuthTokenFile: func(c *ServeConfig) *string { return &c.GithubOAuthTokenFile },
	})
	serveSpecific := []spec[ServeConfig]{
		stringField("addr", defaultAddr, func(c *ServeConfig) *string { return &c.Addr }, validAddr, "bind address (host:port)"),
		durationField("shutdown-timeout", defaultShutdownTimeout, inSeconds, func(c *ServeConfig) *time.Duration { return &c.ShutdownTimeout }, positive, "graceful shutdown grace period"),
		secretStringField("apikey", func(c *ServeConfig) *string { return &c.APIKey }, required, "required inbound API key clients must present (secret)"),
		durationField("outbound-timeout", defaultOutboundTimeout, inSeconds, func(c *ServeConfig) *time.Duration { return &c.OutboundTimeout }, positive, "buffered upstream response timeout"),
		durationField("stream-idle-timeout", defaultStreamIdleTimeout, inSeconds, func(c *ServeConfig) *time.Duration { return &c.StreamIdleTimeout }, positive, "upstream stream idle timeout"),
		durationField("stream-keepalive-interval", defaultStreamKeepaliveInterval, inSeconds, func(c *ServeConfig) *time.Duration { return &c.StreamKeepaliveInterval }, positive, "OpenAI stream keepalive interval"),
		durationField("write-timeout", defaultWriteTimeout, inSeconds, func(c *ServeConfig) *time.Duration { return &c.WriteTimeout }, positive, "per-write downstream timeout"),
		durationField("response-header-timeout", defaultResponseHeaderTimeout, inSeconds, func(c *ServeConfig) *time.Duration { return &c.ResponseHeaderTimeout }, positive, "upstream response-header timeout"),
		durationField("ws-handshake-timeout", defaultWebSocketHandshakeTimeout, inSeconds, func(c *ServeConfig) *time.Duration { return &c.WebSocketHandshakeTimeout }, positive, "upstream WebSocket handshake timeout"),
		int64Field("max-request-bytes", defaultMaxRequestBytes, func(c *ServeConfig) *int64 { return &c.MaxRequestBytes }, positive, "maximum inbound request body size in bytes"),
		int64Field("max-buffered-response-bytes", defaultMaxBufferedResponseBytes, func(c *ServeConfig) *int64 { return &c.MaxBufferedResponseBytes }, positive, "maximum buffered upstream response body size in bytes"),
		boolField("anthropic-catalog-model-id-normalization-enabled", defaultAnthropicCatalogModelIDNormalizationEnabled, func(c *ServeConfig) *bool { return &c.AnthropicCatalogModelIDNormalizationEnabled }, "normalize Anthropic-vendored Claude model IDs to hyphenated slugs (opt-in)"),
		boolField("shim-nop-enabled", defaultShimNopEnabled, func(c *ServeConfig) *bool { return &c.ShimNopEnabled }, "enable the canonical no-op shim"),
		boolField("shim-responses-item-id-stabilizer-enabled", defaultShimResponsesItemIDStabilizerEnabled, func(c *ServeConfig) *bool { return &c.ShimResponsesItemIDStabilizerEnabled }, "stabilize churning OpenAI Responses item ids (opt-in)"),
		boolField("shim-model-override-enabled", defaultShimModelOverrideEnabled, func(c *ServeConfig) *bool { return &c.ShimModelOverrideEnabled }, "substitute configured upstream model IDs in inference requests (opt-in)"),
		stringMapField("model-overrides", func(c *ServeConfig) *map[string]string { return &c.ModelOverrides }, parseModelOverrides, "request model overrides (source=target,...)"),
		stringField("responses-chat-models", "", func(c *ServeConfig) *string { return &c.ResponsesChatModels }, nil, "comma-separated model IDs to serve via Chat Completions on HTTP Responses"),
		boolField("shim-usage-meter-enabled", defaultShimUsageMeterEnabled, func(c *ServeConfig) *bool { return &c.ShimUsageMeterEnabled }, "persist native Turns; exposes unauthenticated reports on --addr (opt-in)"),
		stringField("usage-db-path", defaultUsageDBPath(), func(c *ServeConfig) *string { return &c.UsageDBPath }, validUsageDBPath, "path to the private local usage SQLite database"),
		durationField("usage-pricing-refresh-interval", defaultUsagePricingRefreshInterval, inHours, func(c *ServeConfig) *time.Duration { return &c.UsagePricingRefreshInterval }, nonNegative, "models.dev pricing refresh cadence (0 pins the embedded floor)"),
		durationField("shim-hook-overrun-threshold", defaultShimHookOverrunThreshold, inSeconds, func(c *ServeConfig) *time.Duration { return &c.ShimHookOverrunThreshold }, nonNegative, "warn when a post-commit shim hook remains in flight (0 disables monitoring)"),
		boolField("codex-catalog-enabled", defaultCodexCatalogEnabled, func(c *ServeConfig) *bool { return &c.CodexCatalogEnabled }, "enable the Codex client-shaped catalog"),
		stringMapField("codex-catalog-model-aliases", func(c *ServeConfig) *map[string]string { return &c.CodexCatalogModelAliases }, parseCodexCatalogModelAliases, "Codex catalog aliases (live-alias=metadata-source,...)"),
		stringField("codex-auto-review-model", defaultCodexAutoReviewModel, func(c *ServeConfig) *string { return &c.CodexAutoReviewModel }, nil, "reviewer model injected into the Codex catalog"),
		stringMapField("codex-auto-review-model-overrides", func(c *ServeConfig) *map[string]string { return &c.CodexAutoReviewModelOverrides }, parseAutoReviewModelOverrides, "per-main-model reviewer overrides (main=reviewer,...)"),
		boolField("codex-catalog-override-limits", defaultCodexOverrideLimits, func(c *ServeConfig) *bool { return &c.CodexOverrideLimits }, "override Codex catalog limits with live Copilot limits"),
		durationField("codex-catalog-refresh-interval", defaultCodexCatalogRefreshInterval, inHours, func(c *ServeConfig) *time.Duration { return &c.CodexCatalogRefreshInterval }, nonNegative, "Codex models.json refresh cadence (0 pins the embedded floor)"),
		secretStringField("github-oauth-token", func(c *ServeConfig) *string { return &c.GithubOAuthToken }, nil, "inline GitHub OAuth token (secret; precedence over the GitHub OAuth token file)"),
		intField("startup-mint-retries", defaultStartupMintRetries, func(c *ServeConfig) *int { return &c.StartupMintRetries }, nonNegative, "transient startup-mint retries (total attempts = 1 + N)"),
		stringField("vscode-version", defaultVSCodeVersionFallback, func(c *ServeConfig) *string { return &c.VSCodeVersionFallback }, bareVersion, "impersonation: bare VS Code version fallback"),
		stringField("plugin-version", defaultPluginVersionFallback, func(c *ServeConfig) *string { return &c.PluginVersionFallback }, bareVersion, "impersonation: bare Copilot Chat version fallback"),
		stringField("copilot-integration-id", defaultCopilotIntegrationID, func(c *ServeConfig) *string { return &c.CopilotIntegrationID }, nil, "impersonation: Copilot-Integration-Id header value"),
		stringField("github-api-version", defaultGithubAPIVersion, func(c *ServeConfig) *string { return &c.GithubAPIVersion }, nil, "impersonation: X-GitHub-Api-Version header value"),
		durationField("impersonation-refresh-interval", defaultImpersonationRefreshInterval, inHours, func(c *ServeConfig) *time.Duration { return &c.ImpersonationRefreshInterval }, nonNegative, "impersonation version re-discovery cadence (0 disables discovery)"),
	}
	return append(common, serveSpecific...), configPath
}

// ServeFlags bundles the parsed flag pointers for `copilotd serve`. It is an
// opaque handle produced by RegisterServe and consumed by Resolve.
type ServeFlags struct {
	fs         *ff.FlagSet
	specs      []spec[ServeConfig]
	configPath *configPathField[ServeConfig]
}

// RegisterServe declares the common operational flags first, followed by the
// serve-specific flags, on a single command-local flag set.
func RegisterServe(fs *ff.FlagSet) *ServeFlags {
	specs, configPath := serveSpecs()
	f := &ServeFlags{fs: fs, specs: specs, configPath: configPath}
	for _, s := range f.specs {
		s.register(fs)
	}

	return f
}

// Resolve layers env and TOML file over the parsed flags (precedence
// flags > env > file > default) and validates, returning the ServeConfig.
// Invalid configuration returns an error with no usable config, so callers fail
// fast before binding a listener.
//
// The env layer is applied by hand (rather than via ff's own env support)
// because ff reads the OS environment directly; injecting lookupEnv keeps Resolve
// pure and testable.
func (f *ServeFlags) Resolve(lookupEnv func(string) (string, bool)) (ServeConfig, error) {
	set := setFlags(f.fs)
	path := resolveConfigPath(set, f.configPath.flagValue(), lookupEnv)
	var cfg ServeConfig
	err := resolve(
		f.specs,
		f.fs,
		&cfg,
		path,
		lookupEnv,
	)
	if err != nil {
		return ServeConfig{}, err
	}
	return cfg, nil
}

type stringMapSyntax struct {
	settingName string
	pairForm    string
	keyLabel    string
	valueLabel  string
}

func parseStringMap(raw string, syntax stringMapSyntax, validatePair func(string, string) error) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	values := make(map[string]string)
	for _, segment := range strings.Split(raw, ",") {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			continue
		}
		pair := strings.SplitN(segment, "=", 2)
		if len(pair) != 2 {
			return nil, fmt.Errorf("invalid %s segment %q: expected %s", syntax.settingName, segment, syntax.pairForm)
		}
		key := strings.TrimSpace(pair[0])
		value := strings.TrimSpace(pair[1])
		if key == "" {
			return nil, fmt.Errorf("invalid %s segment %q: %s is empty", syntax.settingName, segment, syntax.keyLabel)
		}
		if value == "" {
			return nil, fmt.Errorf("invalid %s segment %q: %s is empty", syntax.settingName, segment, syntax.valueLabel)
		}
		if _, exists := values[key]; exists {
			return nil, fmt.Errorf("invalid %s: duplicate %s %q", syntax.settingName, syntax.keyLabel, key)
		}
		if validatePair != nil {
			if err := validatePair(key, value); err != nil {
				return nil, err
			}
		}
		values[key] = value
	}
	if len(values) == 0 {
		return nil, nil
	}
	return values, nil
}

func parseCodexCatalogModelAliases(raw string) (map[string]string, error) {
	const setting = "codex-catalog-model-aliases"
	return parseStringMap(raw, stringMapSyntax{
		settingName: setting,
		pairForm:    "alias=source",
		keyLabel:    "alias",
		valueLabel:  "metadata source",
	}, func(alias, source string) error {
		if alias == source {
			return fmt.Errorf("invalid %s: alias %q maps to itself", setting, alias)
		}
		return nil
	})
}

func parseAutoReviewModelOverrides(raw string) (map[string]string, error) {
	return parseStringMap(raw, stringMapSyntax{
		settingName: "codex-auto-review-model-overrides",
		pairForm:    "main=reviewer",
		keyLabel:    "main model",
		valueLabel:  "reviewer model",
	}, nil)
}

// parseModelOverrides parses the Model override map. Self-mappings are valid
// no-ops. IDs must be valid UTF-8 so a target is sent exactly as configured and
// a source can match a decoded request model.
func parseModelOverrides(raw string) (map[string]string, error) {
	const setting = "model-overrides"
	return parseStringMap(raw, stringMapSyntax{
		settingName: setting,
		pairForm:    "source=target",
		keyLabel:    "source model",
		valueLabel:  "target model",
	}, func(source, target string) error {
		if !utf8.ValidString(source) || !utf8.ValidString(target) {
			return fmt.Errorf("invalid %s: rule %q=%q is not valid UTF-8", setting, source, target)
		}
		return nil
	})
}

// defaultOAuthTokenFile is the default path to the GitHub OAuth token file:
// <os.UserConfigDir()>/copilotd/github-oauth-token. If the user config dir cannot
// be determined it falls back to a relative path, so flag registration never
// fails.
func defaultOAuthTokenFile() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return filepath.Join("copilotd", "github-oauth-token")
	}
	return filepath.Join(dir, "copilotd", "github-oauth-token")
}

func validUsageDBPath(key, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", key)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("invalid %s: path contains NUL", key)
	}
	clean := filepath.Clean(value)
	if clean == "." || clean == string(filepath.Separator) || strings.HasSuffix(value, string(filepath.Separator)) {
		return fmt.Errorf("invalid %s %q: path must name a database file", key, value)
	}
	return nil
}

// setFlags returns the set of long flag names that were explicitly set on the
// command line, used to drive the flag layer of precedence.
func setFlags(fs *ff.FlagSet) map[string]bool {
	set := make(map[string]bool)
	_ = fs.WalkFlags(func(f ff.Flag) error {
		if name, ok := f.GetLongName(); ok && f.IsSet() {
			set[name] = true
		}
		return nil
	})
	return set
}

// resolveConfigPath picks the TOML file path with flag > env precedence.
func resolveConfigPath(set map[string]bool, flagVal string, lookupEnv func(string) (string, bool)) string {
	if set["config"] {
		return flagVal
	}
	if v, ok := lookupEnv(envVarName("config")); ok {
		return v
	}
	return ""
}

// envVarName maps a canonical key to its environment variable, following the
// same convention ff uses: "log-level" -> "COPILOTD_LOG_LEVEL".
func envVarName(key string) string {
	return envPrefix + "_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
}

// LoginConfig is the resolved, validated configuration for `copilotd login`. It
// carries the common operational logging fields and the GitHub OAuth token file
// write target, plus the two device-flow knobs. None of its fields is a secret, so
// LogValue enumerates them all.
type LoginConfig struct {
	LogLevel  string
	LogFormat string
	LogFile   string // empty = stderr

	// GithubOAuthTokenFile is the path login writes the raw GitHub OAuth token to
	// (the same command-local setting serve reads). It is a path, not the secret.
	GithubOAuthTokenFile string

	// GithubClientID is the device-flow OAuth app client id; GithubScope is the
	// requested scope. Both are non-secret knobs, validated non-empty.
	GithubClientID string
	GithubScope    string
}

// LogValue implements slog.LogValuer. Every login field is non-secret, so all
// are enumerated; the token itself is never held by LoginConfig.
func (c LoginConfig) LogValue() slog.Value {
	specs := loginSpecs()
	attrs := appendSpecLogAttrs(make([]slog.Attr, 0, len(specs.order)), specs.order, &c)
	return slog.GroupValue(attrs...)
}

type loginSpecTable struct {
	order      []spec[LoginConfig]
	configPath *configPathField[LoginConfig]
}

// loginSpecs declares the shared operational settings first, followed by the
// two login-specific settings, preserving registration, resolution, validation,
// and logging order from one set of descriptors.
func loginSpecs() loginSpecTable {
	common, configPath := commonFields(commonTargets[LoginConfig]{
		logLevel:             func(c *LoginConfig) *string { return &c.LogLevel },
		logFormat:            func(c *LoginConfig) *string { return &c.LogFormat },
		logFile:              func(c *LoginConfig) *string { return &c.LogFile },
		githubOAuthTokenFile: func(c *LoginConfig) *string { return &c.GithubOAuthTokenFile },
	})
	loginSpecific := []spec[LoginConfig]{
		stringField("github-client-id", defaultGithubClientID, func(c *LoginConfig) *string { return &c.GithubClientID }, required, "device-flow OAuth app client id (override for GitHub Enterprise Server)"),
		stringField("github-scope", defaultGithubScope, func(c *LoginConfig) *string { return &c.GithubScope }, required, "device-flow OAuth scope"),
	}
	return loginSpecTable{
		order:      append(common, loginSpecific...),
		configPath: configPath,
	}
}

// LoginFlags is the opaque registered descriptor handle for `copilotd login`.
type LoginFlags struct {
	fs    *ff.FlagSet
	specs loginSpecTable
}

// RegisterLogin declares the common operational flags first, followed by the
// login-specific flags, on a single command-local flag set.
func RegisterLogin(fs *ff.FlagSet) *LoginFlags {
	f := &LoginFlags{fs: fs, specs: loginSpecs()}
	for _, s := range f.specs.order {
		s.register(fs)
	}
	return f
}

// Resolve layers env and TOML over the parsed flags (precedence
// flags > env > file > default) and validates, returning the LoginConfig.
func (f *LoginFlags) Resolve(lookupEnv func(string) (string, bool)) (LoginConfig, error) {
	set := setFlags(f.fs)
	path := resolveConfigPath(set, f.specs.configPath.flagValue(), lookupEnv)
	cfg := LoginConfig{}
	if err := resolve(f.specs.order, f.fs, &cfg, path, lookupEnv); err != nil {
		return LoginConfig{}, err
	}
	return cfg, nil
}
