package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Paths resolves all standard files and directories under a vault root.
type Paths struct {
	VaultRoot        string
	ConfigFile       string
	KGDir            string
	PlaneDir         string
	StateDB          string
	PlaneConfig      string
	EgressConfig     string
	ServicesConfig   string
	RemoteConfig     string
	ArtifactsConfig  string
	HealConfig       string
	IndexDir         string
	VaultDB          string
	MemoryDir        string
	MemoryDB         string
	BoundariesConfig string
	CaptureDir       string
	CaptureConfig    string
	CaptureInbox     string
}

// ExpandUser expands a leading "~" or "~/" using the current user's home directory.
func ExpandUser(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return trimmed
		}
		if trimmed == "~" {
			return home
		}
		return filepath.Join(home, trimmed[2:])
	}
	return trimmed
}

// DiscoverVault locates the vault root using precedence:
//  1. explicit path argument (if non-empty)
//  2. KG_VAULT environment variable
//  3. upward walk from current working directory searching for config.yaml or .kg/
func DiscoverVault(explicit string) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		abs, err := filepath.Abs(ExpandUser(s))
		if err != nil {
			return "", fmt.Errorf("resolve explicit vault %q: %w", s, err)
		}
		return abs, nil
	}
	if env := strings.TrimSpace(os.Getenv("KG_VAULT")); env != "" {
		abs, err := filepath.Abs(ExpandUser(env))
		if err != nil {
			return "", fmt.Errorf("resolve KG_VAULT %q: %w", env, err)
		}
		return abs, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}
	dir := cwd
	for {
		if fileExists(filepath.Join(dir, "config.yaml")) || dirExists(filepath.Join(dir, ".kg")) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("could not discover vault root from %q (set KG_VAULT or --vault)", cwd)
}

// VaultPaths returns canonical paths under the given vault root.
// Respects KG_EGRESS_CONFIG and KG_HEAL_CONFIG overrides matching Python behavior.
func VaultPaths(vault string) Paths {
	root := ExpandUser(vault)
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	kgDir := filepath.Join(root, ".kg")
	planeDir := filepath.Join(kgDir, "plane")
	indexDir := filepath.Join(kgDir, "index")
	memoryDir := filepath.Join(kgDir, "memory")
	captureDir := filepath.Join(kgDir, "capture")

	egressCfg := filepath.Join(planeDir, "egress.yaml")
	if env := strings.TrimSpace(os.Getenv("KG_EGRESS_CONFIG")); env != "" {
		egressCfg = ExpandUser(env)
	}
	healCfg := filepath.Join(planeDir, "heal.yaml")
	if env := strings.TrimSpace(os.Getenv("KG_HEAL_CONFIG")); env != "" {
		healCfg = ExpandUser(env)
	}

	return Paths{
		VaultRoot:        root,
		ConfigFile:       filepath.Join(root, "config.yaml"),
		KGDir:            kgDir,
		PlaneDir:         planeDir,
		StateDB:          filepath.Join(planeDir, "state.db"),
		PlaneConfig:      filepath.Join(planeDir, "config.yaml"),
		EgressConfig:     egressCfg,
		ServicesConfig:   filepath.Join(planeDir, "services.yaml"),
		RemoteConfig:     filepath.Join(planeDir, "remote.yaml"),
		ArtifactsConfig:  filepath.Join(planeDir, "artifacts.yaml"),
		HealConfig:       healCfg,
		IndexDir:         indexDir,
		VaultDB:          filepath.Join(indexDir, "vault.db"),
		MemoryDir:        memoryDir,
		MemoryDB:         filepath.Join(memoryDir, "memory.db"),
		BoundariesConfig: filepath.Join(memoryDir, "boundaries.yaml"),
		CaptureDir:       captureDir,
		CaptureConfig:    filepath.Join(captureDir, "config.yaml"),
		CaptureInbox:     filepath.Join(captureDir, "inbox"),
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func readOptionalYAML(path string, target any) (bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %q: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return true, nil
	}
	if err := yaml.Unmarshal(raw, target); err != nil {
		return true, fmt.Errorf("parse yaml %q: %w", path, err)
	}
	return true, nil
}

// ── 1. config.yaml (ProjectConfig) ────────────────────────────────────────────

type ProjectMeta struct {
	Name      string `yaml:"name" json:"name"`
	Version   string `yaml:"version" json:"version"`
	Author    string `yaml:"author" json:"author"`
	VaultType string `yaml:"vault_type" json:"vault_type"`
}

type DomainConfig struct {
	Key        string   `yaml:"-" json:"key"`
	Label      string   `yaml:"label" json:"label"`
	Icon       string   `yaml:"icon" json:"icon"`
	SubDomains []string `yaml:"sub_domains" json:"sub_domains"`
}

type EntryTypeConfig struct {
	Key         string `yaml:"-" json:"key"`
	Label       string `yaml:"label" json:"label"`
	Description string `yaml:"description" json:"description"`
	Template    string `yaml:"template" json:"template"`
}

type APIKeyConfig struct {
	Key         string  `yaml:"key" json:"key"`
	Model       string  `yaml:"model" json:"model"`
	Weight      float64 `yaml:"weight" json:"weight"`
	Description string  `yaml:"description" json:"description"`
}

type AskLLMConfig struct {
	BaseURL string `yaml:"base_url" json:"base_url"`
	Model   string `yaml:"model" json:"model"`
	Key     string `yaml:"key" json:"key"`
}

type AgentConfig struct {
	Model               string         `yaml:"model" json:"model"`
	EmbeddingModel      string         `yaml:"embedding_model" json:"embedding_model"`
	EmbeddingDim        int            `yaml:"embedding_dim" json:"embedding_dim"`
	VectorDB            string         `yaml:"vector_db" json:"vector_db"`
	VectorDBPath        string         `yaml:"vector_db_path" json:"vector_db_path"`
	GraphDB             string         `yaml:"graph_db" json:"graph_db"`
	GraphDBPath         string         `yaml:"graph_db_path" json:"graph_db_path"`
	ConfidenceThreshold float64        `yaml:"confidence_threshold" json:"confidence_threshold"`
	SearchAlpha         float64        `yaml:"search_alpha" json:"search_alpha"`
	APIKeys             []APIKeyConfig `yaml:"api_keys" json:"api_keys"`
	BaseURL             string         `yaml:"base_url" json:"base_url"`
	BM25B               float64        `yaml:"bm25_b" json:"bm25_b"`
	BM25K1              float64        `yaml:"bm25_k1" json:"bm25_k1"`
	Ask                 *AskLLMConfig  `yaml:"ask" json:"ask,omitempty"`
	ModelServer         string         `yaml:"model_server" json:"model_server"`
}

type ReviewConfig struct {
	CycleDays            int      `yaml:"cycle_days" json:"cycle_days"`
	AutoFlagOutdatedDays int      `yaml:"auto_flag_outdated_days" json:"auto_flag_outdated_days"`
	DomainsPriority      []string `yaml:"domains_priority" json:"domains_priority"`
}

type FallbackConfig struct {
	Enabled    bool   `yaml:"enabled" json:"enabled"`
	KeyIndex   int    `yaml:"key_index" json:"key_index"`
	AutoIngest bool   `yaml:"auto_ingest" json:"auto_ingest"`
	AutoSync   bool   `yaml:"auto_sync" json:"auto_sync"`
	EntryType  string `yaml:"entry_type" json:"entry_type"`
	Depth      string `yaml:"depth" json:"depth"`
}

type ProjectConfig struct {
	RootPath    string                     `yaml:"-" json:"root_path"`
	Project     ProjectMeta                `yaml:"project" json:"project"`
	Domains     map[string]DomainConfig    `yaml:"domains" json:"domains"`
	EntryTypes  map[string]EntryTypeConfig `yaml:"entry_types" json:"entry_types"`
	DepthLevels map[string]string          `yaml:"depth_levels" json:"depth_levels"`
	Scopes      map[string]string          `yaml:"scopes" json:"scopes"`
	Agent       AgentConfig                `yaml:"agent" json:"agent"`
	Review      ReviewConfig               `yaml:"review" json:"review"`
	Fallback    FallbackConfig             `yaml:"fallback" json:"fallback"`
}

// LoadProjectConfig reads `<vault>/config.yaml` with defaults matching agents/config.py.
func LoadProjectConfig(vault string) (*ProjectConfig, error) {
	paths := VaultPaths(vault)
	cfg := &ProjectConfig{
		RootPath: paths.VaultRoot,
		Project: ProjectMeta{
			Name:      "Knowledge Graph",
			Version:   "0.1.0",
			VaultType: "obsidian",
		},
		Agent: AgentConfig{
			Model:               "claude-sonnet-4-20250514",
			EmbeddingModel:      "all-MiniLM-L6-v2",
			EmbeddingDim:        384,
			ConfidenceThreshold: 0.7,
			SearchAlpha:         0.7,
			BM25B:               0.75,
			BM25K1:              1.5,
		},
		Review: ReviewConfig{
			CycleDays:            30,
			AutoFlagOutdatedDays: 180,
		},
		Fallback: FallbackConfig{
			Enabled:    true,
			AutoIngest: true,
			AutoSync:   true,
			EntryType:  "research",
			Depth:      "intermediate",
		},
	}

	raw, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		return nil, fmt.Errorf("read config.yaml %q: %w", paths.ConfigFile, err)
	}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config.yaml %q: %w", paths.ConfigFile, err)
	}
	if cfg.Agent.Ask != nil && (cfg.Agent.Ask.BaseURL == "" || cfg.Agent.Ask.Model == "") {
		return nil, errors.New("agent.ask requires both base_url and model")
	}
	for k, d := range cfg.Domains {
		d.Key = k
		if d.Label == "" {
			d.Label = k
		}
		cfg.Domains[k] = d
	}
	for k, et := range cfg.EntryTypes {
		et.Key = k
		if et.Label == "" {
			et.Label = k
		}
		if et.Template == "" {
			et.Template = "knowledge-entry"
		}
		cfg.EntryTypes[k] = et
	}
	for i := range cfg.Agent.APIKeys {
		if cfg.Agent.APIKeys[i].Weight == 0 {
			cfg.Agent.APIKeys[i].Weight = 1.0
		}
		if cfg.Agent.APIKeys[i].Model == "" {
			cfg.Agent.APIKeys[i].Model = "claude-sonnet-4-20250514"
		}
	}
	return cfg, nil
}

// ── 2. plane.yaml (.kg/plane/config.yaml) ─────────────────────────────────────

type PlaneServicesSection struct {
	IgnorePrefixes []string `yaml:"ignore_prefixes" json:"ignore_prefixes"`
}

type PlaneSessionsSection struct {
	Days           int               `yaml:"days" json:"days"`
	GitHubSnapshot string            `yaml:"github_snapshot" json:"github_snapshot"`
	Resume         map[string]string `yaml:"resume" json:"resume"`
	Orca           *bool             `yaml:"orca" json:"orca"`
}

type PlaneOverviewSection struct {
	KeyServices []string `yaml:"key_services" json:"key_services"`
}

type PlaneConfig struct {
	Services PlaneServicesSection `yaml:"services" json:"services"`
	Sessions PlaneSessionsSection `yaml:"sessions" json:"sessions"`
	Overview PlaneOverviewSection `yaml:"overview" json:"overview"`
}

// LoadPlaneConfig reads `<vault>/.kg/plane/config.yaml` (optional).
func LoadPlaneConfig(vault string) (*PlaneConfig, error) {
	defaultOrca := true
	cfg := &PlaneConfig{
		Sessions: PlaneSessionsSection{
			Days: 7,
			Orca: &defaultOrca,
		},
	}
	if _, err := readOptionalYAML(VaultPaths(vault).PlaneConfig, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ── 3. egress.yaml (.kg/plane/egress.yaml) ────────────────────────────────────

type EgressControllerConfig struct {
	URL        string `yaml:"url" json:"url"`
	Group      string `yaml:"group" json:"group"`
	SecretEnv  string `yaml:"secret_env" json:"secret_env"`
	SecretFile string `yaml:"secret_file" json:"secret_file"`
}

type EgressLineConfig struct {
	Name          string                  `yaml:"name" json:"name"`
	Proxy         string                  `yaml:"proxy" json:"proxy"`
	Controller    *EgressControllerConfig `yaml:"controller" json:"controller,omitempty"`
	TraceURL      string                  `yaml:"trace_url" json:"trace_url"`
	ExpectIPs     []string                `yaml:"expect_ips" json:"expect_ips"`
	ExpectIPsEnv  string                  `yaml:"expect_ips_env" json:"expect_ips_env"`
	ExpectCountry string                  `yaml:"expect_country" json:"expect_country"`
	TargetHosts   []string                `yaml:"target_hosts" json:"target_hosts"`
}

type EgressDirectLeakConfig struct {
	Processes []string `yaml:"processes" json:"processes"`
}

type EgressPurityConfig struct {
	Enabled    bool                   `yaml:"enabled" json:"enabled"`
	EveryS     int                    `yaml:"every_s" json:"every_s"`
	ProfileURL string                 `yaml:"profile_url" json:"profile_url"`
	DNSLeak    bool                   `yaml:"dns_leak" json:"dns_leak"`
	DirectLeak EgressDirectLeakConfig `yaml:"direct_leak" json:"direct_leak"`
}

type EgressConfig struct {
	IntervalS          int                `yaml:"interval_s" json:"interval_s"`
	AvailabilityTarget float64            `yaml:"availability_target" json:"availability_target"`
	RecheckDelayS      int                `yaml:"recheck_delay_s" json:"recheck_delay_s"`
	WakeGraceS         int                `yaml:"wake_grace_s" json:"wake_grace_s"`
	PMSet              bool               `yaml:"pmset" json:"pmset"`
	Lines              []EgressLineConfig `yaml:"lines" json:"lines"`
	Purity             EgressPurityConfig `yaml:"purity" json:"purity"`
}

// LoadEgressConfig reads egress.yaml (optional).
func LoadEgressConfig(vault string) (*EgressConfig, error) {
	cfg := &EgressConfig{
		IntervalS:          60,
		AvailabilityTarget: 0.995,
		RecheckDelayS:      75,
		WakeGraceS:         120,
		Purity: EgressPurityConfig{
			EveryS: 3600,
		},
	}
	if _, err := readOptionalYAML(VaultPaths(vault).EgressConfig, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ── 4. services.yaml (.kg/plane/services.yaml) ────────────────────────────────

type ServiceHealthConfig struct {
	URL     string `yaml:"url" json:"url"`
	Timeout int    `yaml:"timeout" json:"timeout"`
	Expect  []int  `yaml:"expect" json:"expect"`
}

type ServiceEntryConfig struct {
	About  string               `yaml:"about" json:"about"`
	Group  string               `yaml:"group" json:"group"`
	Repo   string               `yaml:"repo" json:"repo"`
	Port   int                  `yaml:"port" json:"port"`
	Alert  *bool                `yaml:"alert" json:"alert,omitempty"`
	Health *ServiceHealthConfig `yaml:"health" json:"health,omitempty"`
}

type ServiceGroupsConfig struct {
	Mine         []string `yaml:"mine" json:"mine"`
	Tool         []string `yaml:"tool" json:"tool"`
	System       []string `yaml:"system" json:"system"`
	MineCommands []string `yaml:"mine_commands" json:"mine_commands"`
}

type ServiceIgnoreConfig struct {
	Labels      []string `yaml:"labels" json:"labels"`
	Exposed     []string `yaml:"exposed" json:"exposed"`
	FilterNoisy *bool    `yaml:"filter_noisy" json:"filter_noisy,omitempty"`
}

type ServicesConfig struct {
	Groups   ServiceGroupsConfig           `yaml:"groups" json:"groups"`
	Ignore   ServiceIgnoreConfig           `yaml:"ignore" json:"ignore"`
	Services map[string]ServiceEntryConfig `yaml:"services" json:"services"`
}

// LoadServicesConfig reads services.yaml (optional).
func LoadServicesConfig(vault string) (*ServicesConfig, error) {
	defaultFilter := true
	cfg := &ServicesConfig{
		Ignore: ServiceIgnoreConfig{
			FilterNoisy: &defaultFilter,
		},
		Services: make(map[string]ServiceEntryConfig),
	}
	if _, err := readOptionalYAML(VaultPaths(vault).ServicesConfig, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ── 5. remote.yaml (.kg/plane/remote.yaml) ────────────────────────────────────

type RemoteHeartbeatConfig struct {
	Path    string `yaml:"path" json:"path"`
	MaxAgeS int    `yaml:"max_age_s" json:"max_age_s"`
}

type RemotePushConfig struct {
	Ledger    string   `yaml:"ledger" json:"ledger"`
	Channels  []string `yaml:"channels" json:"channels"`
	FailAfter int      `yaml:"fail_after" json:"fail_after"`
}

type RemoteRoutesConfig struct {
	Config string `yaml:"config" json:"config"`
	Python string `yaml:"python" json:"python"`
}

type RemoteServiceConfig struct {
	About     string                 `yaml:"about" json:"about"`
	Repo      string                 `yaml:"repo" json:"repo"`
	Dir       string                 `yaml:"dir" json:"dir"`
	Heartbeat *RemoteHeartbeatConfig `yaml:"heartbeat" json:"heartbeat,omitempty"`
	Push      *RemotePushConfig      `yaml:"push" json:"push,omitempty"`
	FaresDB   string                 `yaml:"fares_db" json:"fares_db"`
	Routes    *RemoteRoutesConfig    `yaml:"routes" json:"routes,omitempty"`
}

type RemoteHostConfig struct {
	SSH      string                         `yaml:"ssh" json:"ssh"`
	Services map[string]RemoteServiceConfig `yaml:"services" json:"services"`
}

type RemoteConfig struct {
	Hosts map[string]RemoteHostConfig `yaml:"hosts" json:"hosts"`
}

// LoadRemoteConfig reads remote.yaml (optional).
func LoadRemoteConfig(vault string) (*RemoteConfig, error) {
	cfg := &RemoteConfig{
		Hosts: make(map[string]RemoteHostConfig),
	}
	if _, err := readOptionalYAML(VaultPaths(vault).RemoteConfig, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ── 6. artifacts.yaml (.kg/plane/artifacts.yaml) ──────────────────────────────

type ArtifactLocalDir struct {
	Path   string   `yaml:"path" json:"path"`
	Origin string   `yaml:"origin" json:"origin"`
	Glob   []string `yaml:"glob" json:"glob"`
}

type ArtifactOrcaConfig struct {
	Enabled *bool    `yaml:"enabled" json:"enabled,omitempty"`
	Shares  []string `yaml:"shares" json:"shares"`
}

type ArtifactClaudeConfig struct {
	Import string `yaml:"import" json:"import"`
}

type ArtifactSensitiveConfig struct {
	InternalDomains []string `yaml:"internal_domains" json:"internal_domains"`
}

type ArtifactsConfig struct {
	Local        []ArtifactLocalDir      `yaml:"local" json:"local"`
	Orca         ArtifactOrcaConfig      `yaml:"orca" json:"orca"`
	Claude       ArtifactClaudeConfig    `yaml:"claude" json:"claude"`
	Sensitive    ArtifactSensitiveConfig `yaml:"sensitive" json:"sensitive"`
	PreviewRoots []string                `yaml:"preview_roots" json:"preview_roots"`
	MaxBytes     int                     `yaml:"max_bytes" json:"max_bytes"`
}

// LoadArtifactsConfig reads artifacts.yaml (optional).
func LoadArtifactsConfig(vault string) (*ArtifactsConfig, error) {
	defaultOrca := true
	cfg := &ArtifactsConfig{
		Orca:     ArtifactOrcaConfig{Enabled: &defaultOrca},
		MaxBytes: 2_000_000,
	}
	if _, err := readOptionalYAML(VaultPaths(vault).ArtifactsConfig, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ── 7. heal.yaml (.kg/plane/heal.yaml) ────────────────────────────────────────

type HealActionsConfig struct {
	EgressPause    string `yaml:"egress_pause" json:"egress_pause"`
	ServiceRestart string `yaml:"service_restart" json:"service_restart"`
	IndexStale     string `yaml:"index_stale" json:"index_stale"`
}

type HealHubConfig struct {
	ConfigFile string `yaml:"config_file" json:"config_file"`
	Timeout    int    `yaml:"timeout" json:"timeout"`
}

type HealNotifyConfig struct {
	MinSeverity string   `yaml:"min_severity" json:"min_severity"`
	MuteRules   []string `yaml:"mute_rules" json:"mute_rules"`
	SilenceDays int      `yaml:"silence_days" json:"silence_days"`
	Desktop     bool     `yaml:"desktop" json:"desktop"`
}

type HealEgressConfig struct {
	Rules         []string `yaml:"rules" json:"rules"`
	Capability    string   `yaml:"capability" json:"capability"`
	MaxPauseHours int      `yaml:"max_pause_hours" json:"max_pause_hours"`
}

type HealServiceRestartConfig struct {
	Rules          []string `yaml:"rules" json:"rules"`
	Groups         []string `yaml:"groups" json:"groups"`
	Modes          []string `yaml:"modes" json:"modes"`
	PerHour        int      `yaml:"per_hour" json:"per_hour"`
	RecheckMinutes int      `yaml:"recheck_minutes" json:"recheck_minutes"`
}

type HealRetroConfig struct {
	MinMinutes int `yaml:"min_minutes" json:"min_minutes"`
	RepeatDays int `yaml:"repeat_days" json:"repeat_days"`
}

type HealConfig struct {
	Actions        HealActionsConfig        `yaml:"actions" json:"actions"`
	Hub            HealHubConfig            `yaml:"hub" json:"hub"`
	Notify         HealNotifyConfig         `yaml:"notify" json:"notify"`
	Egress         HealEgressConfig         `yaml:"egress" json:"egress"`
	ServiceRestart HealServiceRestartConfig `yaml:"service_restart" json:"service_restart"`
	Retro          HealRetroConfig          `yaml:"retro" json:"retro"`
	SLO            map[string]float64       `yaml:"slo" json:"slo"`
}

// LoadHealConfig reads heal.yaml (optional) with defaults matching heal.yaml.example.
func LoadHealConfig(vault string) (*HealConfig, error) {
	cfg := &HealConfig{
		Actions: HealActionsConfig{
			EgressPause:    "suggest",
			ServiceRestart: "suggest",
			IndexStale:     "suggest",
		},
		Hub: HealHubConfig{
			ConfigFile: "~/.agent-autoloop/config.json",
			Timeout:    15,
		},
		Notify: HealNotifyConfig{
			MinSeverity: "warning",
			SilenceDays: 7,
		},
		Egress: HealEgressConfig{
			Rules:         []string{"egress.outage"},
			Capability:    "egress",
			MaxPauseHours: 6,
		},
		ServiceRestart: HealServiceRestartConfig{
			Rules:          []string{"service.down", "service.health"},
			Groups:         []string{"mine"},
			Modes:          []string{"keepalive"},
			PerHour:        2,
			RecheckMinutes: 10,
		},
		Retro: HealRetroConfig{
			MinMinutes: 10,
			RepeatDays: 90,
		},
		SLO: map[string]float64{
			"default": 0.99,
			"egress":  0.995,
		},
	}
	if _, err := readOptionalYAML(VaultPaths(vault).HealConfig, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ── 8. capture.yaml (.kg/capture/config.yaml) ─────────────────────────────────

// PathRule accepts either a YAML scalar string or `{path, container, exact}`.
type PathRule struct {
	Path      string `yaml:"path" json:"path"`
	Container bool   `yaml:"container" json:"container"`
	Exact     bool   `yaml:"exact" json:"exact"`
}

func (r *PathRule) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		r.Path = s
		r.Container = false
		r.Exact = false
		return nil
	}
	type rawRule PathRule
	var tmp rawRule
	if err := value.Decode(&tmp); err != nil {
		return err
	}
	*r = PathRule(tmp)
	return nil
}

type CaptureBudgetConfig struct {
	MaxCharsPerBatch     int `yaml:"max_chars_per_batch" json:"max_chars_per_batch"`
	MaxCharsPerSession   int `yaml:"max_chars_per_session" json:"max_chars_per_session"`
	MaxSessionsPerBatch  int `yaml:"max_sessions_per_batch" json:"max_sessions_per_batch"`
	MinUserChars         int `yaml:"min_user_chars" json:"min_user_chars"`
	IdleMinutes          int `yaml:"idle_minutes" json:"idle_minutes"`
	MaxPendingBatches    int `yaml:"max_pending_batches" json:"max_pending_batches"`
	RetryCooldownMinutes int `yaml:"retry_cooldown_minutes" json:"retry_cooldown_minutes"`
	MaxDispatchAttempts  int `yaml:"max_dispatch_attempts" json:"max_dispatch_attempts"`
}

type CaptureBriefConfig struct {
	AIHot bool     `yaml:"aihot" json:"aihot"`
	Extra []string `yaml:"extra" json:"extra"`
}

type CaptureConfig struct {
	Sources   map[string]string   `yaml:"sources" json:"sources"`
	Allow     []PathRule          `yaml:"allow" json:"allow"`
	Deny      []string            `yaml:"deny" json:"deny"`
	StartDate string              `yaml:"start_date" json:"start_date"`
	Budget    CaptureBudgetConfig `yaml:"budget" json:"budget"`
	Brief     CaptureBriefConfig  `yaml:"brief" json:"brief"`
}

// LoadCaptureConfig reads `.kg/capture/config.yaml` (optional).
func LoadCaptureConfig(vault string) (*CaptureConfig, error) {
	cfg := &CaptureConfig{
		Sources: make(map[string]string),
		Budget: CaptureBudgetConfig{
			MaxCharsPerBatch:     120000,
			MaxCharsPerSession:   30000,
			MaxSessionsPerBatch:  25,
			MinUserChars:         60,
			IdleMinutes:          30,
			MaxPendingBatches:    2,
			RetryCooldownMinutes: 30,
			MaxDispatchAttempts:  3,
		},
		Brief: CaptureBriefConfig{AIHot: true},
	}
	if _, err := readOptionalYAML(VaultPaths(vault).CaptureConfig, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ── 9. boundaries.yaml (.kg/memory/boundaries.yaml) ───────────────────────────

var boundaryNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// BoundaryRoot represents one directory rule inside a trust boundary.
type BoundaryRoot struct {
	Path      string // cleaned absolute symlink-resolved path
	RawPath   string // expanded path before symlink resolution
	Container bool
	Exact     bool
}

// BoundaryPolicy describes one trust boundary (e.g. "personal", "work", "school").
type BoundaryPolicy struct {
	Name       string
	Roots      []BoundaryRoot
	Exportable bool
	AllowWrite bool
	AllowL0    bool
}

// BoundariesConfig is the parsed trust-boundary configuration.
// An empty config fails closed (all cwd lookups return nil).
type BoundariesConfig struct {
	Boundaries map[string]BoundaryPolicy
	Deny       []string
	DenyRaw    []string
	SourcePath string
}

// BoundaryMatch is the resolved boundary and optional project for a cwd.
type BoundaryMatch struct {
	Boundary   string
	Project    string
	Exportable bool
	AllowWrite bool
	AllowL0    bool
}

func resolveConfigPath(raw string) (resolved string, expanded string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New(`边界配置里有空路径；主目录要写成带引号的 "~"`)
	}
	expanded = filepath.Clean(ExpandUser(trimmed))
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", "", err
	}
	resolved = abs
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		resolved = filepath.Clean(realPath)
	}
	return resolved, expanded, nil
}

type rawBoundarySpec struct {
	Roots      []PathRule `yaml:"roots"`
	Exportable *bool      `yaml:"exportable"`
	AllowWrite *bool      `yaml:"allow_write"`
	AllowL0    *bool      `yaml:"allow_l0"`
}

type rawBoundariesFile struct {
	Boundaries map[string]rawBoundarySpec `yaml:"boundaries"`
	Deny       []string                   `yaml:"deny"`
}

// ParseBoundariesConfig validates and parses raw boundaries.yaml bytes.
func ParseBoundariesConfig(rawBytes []byte, sourcePath string) (*BoundariesConfig, error) {
	empty := &BoundariesConfig{
		Boundaries: make(map[string]BoundaryPolicy),
		SourcePath: sourcePath,
	}
	if len(strings.TrimSpace(string(rawBytes))) == 0 {
		return empty, nil
	}
	var raw rawBoundariesFile
	if err := yaml.Unmarshal(rawBytes, &raw); err != nil {
		return nil, fmt.Errorf("parse boundaries.yaml: %w", err)
	}

	policies := make(map[string]BoundaryPolicy, len(raw.Boundaries))
	seenOwners := make(map[string]string)

	for name, spec := range raw.Boundaries {
		cleaned := strings.TrimSpace(name)
		if !boundaryNameRE.MatchString(cleaned) {
			return nil, fmt.Errorf("无效的边界名称：%q（仅允许小写字母、数字、-、_）", cleaned)
		}
		roots := make([]BoundaryRoot, 0, len(spec.Roots))
		for _, r := range spec.Roots {
			resolved, expanded, err := resolveConfigPath(r.Path)
			if err != nil {
				return nil, err
			}
			if r.Container && r.Exact {
				return nil, fmt.Errorf("边界目录 %s 不能同时设置 container=true 和 exact=true", resolved)
			}
			if owner, exists := seenOwners[resolved]; exists && owner != cleaned {
				return nil, fmt.Errorf("边界配置冲突：目录 %s 同时声明在 %q 与 %q 中", resolved, owner, cleaned)
			}
			seenOwners[resolved] = cleaned
			roots = append(roots, BoundaryRoot{
				Path:      resolved,
				RawPath:   expanded,
				Container: r.Container,
				Exact:     r.Exact,
			})
		}

		exportable := cleaned != "work"
		if spec.Exportable != nil {
			exportable = *spec.Exportable
		}
		allowWrite := true
		if spec.AllowWrite != nil {
			allowWrite = *spec.AllowWrite
		}
		allowL0 := true
		if spec.AllowL0 != nil {
			allowL0 = *spec.AllowL0
		}

		policies[cleaned] = BoundaryPolicy{
			Name:       cleaned,
			Roots:      roots,
			Exportable: exportable,
			AllowWrite: allowWrite,
			AllowL0:    allowL0,
		}
	}

	denyResolved := make([]string, 0, len(raw.Deny))
	denyRaw := make([]string, 0, len(raw.Deny))
	for _, entry := range raw.Deny {
		resolved, expanded, err := resolveConfigPath(entry)
		if err != nil {
			return nil, err
		}
		denyResolved = append(denyResolved, resolved)
		denyRaw = append(denyRaw, expanded)
	}

	return &BoundariesConfig{
		Boundaries: policies,
		Deny:       denyResolved,
		DenyRaw:    denyRaw,
		SourcePath: sourcePath,
	}, nil
}

// LoadBoundariesConfig reads `<vault>/.kg/memory/boundaries.yaml`.
// Missing file returns an empty fail-closed config with nil error.
func LoadBoundariesConfig(vault string) (*BoundariesConfig, error) {
	file := VaultPaths(vault).BoundariesConfig
	raw, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return &BoundariesConfig{
			Boundaries: make(map[string]BoundaryPolicy),
			SourcePath: file,
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read boundaries.yaml %q: %w", file, err)
	}
	return ParseBoundariesConfig(raw, file)
}
