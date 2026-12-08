// Package config loads and validates the SnappCloud bot configuration.
//
// The bot connects to Mattermost (WebSocket), runs the in-process MCP agent, and
// authorizes each user's query by calling the per-region mcp-authz API. It holds
// no cluster credentials — authorization lives in mcp-authz, one per region.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/snapp-incubator/snappcloud-bot/internal/botoauth"
)

// Config is the root configuration document.
type Config struct {
	AIon       *botoauth.Incoming `yaml:"aionOAuth"`
	Pardis     *botoauth.Outgoing `yaml:"pardisOAuth"`
	Mattermost Mattermost         `yaml:"mattermost"`
	Memory     Memory             `yaml:"memory"`
	Authz      Authz              `yaml:"authz"`
	Agent      Agent              `yaml:"agent"`
	Limits     Limits             `yaml:"limits"`
	API        API                `yaml:"api"`
	Schedules  Schedules          `yaml:"schedules"`
	Alerts     Alerts             `yaml:"alerts"`
	// BestPractice is the scheduled best-practice report to team admins.
	BestPractice BestPractice `yaml:"bestPractice"`
	// UnusedPVCs is the scheduled storage report to team admins.
	UnusedPVCs UnusedPVCs `yaml:"unusedPVCs"`
	// Mail is the SMTP server used for reports.
	Mail Mail `yaml:"mail"`
}

// Mail configures the SMTP server. The password comes from the environment.
type Mail struct {
	Host string `yaml:"host"`
	// Port defaults to 587 (STARTTLS); 465 is TLS from the first byte.
	Port     int    `yaml:"port"`
	Username string `yaml:"username"`
	// PasswordEnv names the env var holding the password (default
	// MAIL_PASSWORD). Required when Username is set.
	PasswordEnv string `yaml:"passwordEnv"`
	// From is the sender, e.g. "SnappCloud <snappcloud-bot@snapp.cab>".
	From string `yaml:"from"`
	// ReplyTo is where replies go; when set, the email invites them.
	ReplyTo string `yaml:"replyTo"`
	// Timeout bounds one message (default 30s).
	Timeout string `yaml:"timeout"`
}

// BestPractice configures the scheduled report of single-instance brokers and
// caches and of PDBs that block drains or let one break a quorum. The bot reads
// it cluster-wide on its own authority, so nothing is sent to a team until a
// cloud admin approves it in AdminChannel.
type BestPractice struct {
	// Enabled turns the feature on (default false).
	Enabled bool `yaml:"enabled"`
	// Path persists reports and the last timer slot (put it on the PVC).
	Path string `yaml:"path"`
	// Schedule is a fixed daily, weekly or biweekly time in
	// schedules.timezone, e.g. "every saturday at 00:00" or "biweekly on
	// saturdays at 06:00" (every two weeks, counted from the last timer slot;
	// `report run bestpractice` does not move it). Empty = no timer, only `report run bestpractice`.
	Schedule string `yaml:"schedule"`
	// CatchUp is how late a slot missed during downtime may still fire
	// (default 12h). Later than that it is skipped, and AdminChannel is told.
	CatchUp string `yaml:"catchUp"`
	// ExpireAfter is how long a report waits for approval (default 48h).
	ExpireAfter string `yaml:"expireAfter"`
	// AdminChannel is the channel ID where previews are posted and approved.
	AdminChannel string `yaml:"adminChannel"`
	// Timeout bounds one job: a build, or an approval with its emails (default 10m).
	Timeout string `yaml:"timeout"`
	// SendInterval spaces the emails out to stay under the mail server's rate
	// limit (default 15s). An email the server refuses for now (4xx) is sent
	// again after 1m, 2m and 3m.
	SendInterval string `yaml:"sendInterval"`
	// Clusters to scan (default every agent cluster).
	Clusters []string `yaml:"clusters"`
	// ExcludeNamespaceSelectors are label selectors (kubectl -l syntax); a
	// namespace matching any of them is left out of the report.
	ExcludeNamespaceSelectors []string `yaml:"excludeNamespaceSelectors"`
	ExcludeTeams              []string `yaml:"excludeTeams"`
	DisabledRules             []string `yaml:"disabledRules"`
	// QuorumImages are the image keywords that mark a StatefulSet as a quorum
	// system (default: openshift-mcp's own list).
	QuorumImages []string `yaml:"quorumImages"`
	// Docs links each topic (pdb, quorum, rabbitmq, redis) to a user-docs page.
	Docs map[string]string `yaml:"docs"`
	// Recipients decides who each report email goes to.
	Recipients ReportRecipients `yaml:"recipients"`
}

// UnusedPVCs configures the scheduled PVC report.
type UnusedPVCs struct {
	Enabled  bool   `yaml:"enabled"`
	Path     string `yaml:"path"`     // reports and timer state on persistent storage
	Schedule string `yaml:"schedule"` // daily, weekly or biweekly in schedules.timezone
	// CatchUp is how late a slot missed during downtime may still fire (default 12h).
	CatchUp string `yaml:"catchUp"`
	// ExpireAfter is how long a report waits for approval (default 48h).
	ExpireAfter string `yaml:"expireAfter"`
	// AdminChannel is the channel ID where previews are posted and approved.
	// Defaults to bestPractice.adminChannel when omitted.
	AdminChannel string   `yaml:"adminChannel"`
	Clusters     []string `yaml:"clusters"` // defaults to all agent clusters
	Timeout      string   `yaml:"timeout"`
	SendInterval string   `yaml:"sendInterval"`
	Cc           []string `yaml:"cc"` // legacy alias merged into recipients.cc
	// Recipients routes each PVC report email by team group, matching bestPractice.recipients.
	Recipients ReportRecipients `yaml:"recipients"`
	// LabelEndpoints enables the candidate label on the configured clusters.
	LabelEndpoints map[string]string `yaml:"labelEndpoints"`
	LabelTokenEnv  string            `yaml:"labelTokenEnv"`
}

// ReportRecipients routes the report's emails. Each group of teams gets one
// email, to the union of its teams' admins (from the Team CRs); the teams in
// no group share one email to Others. Cc is on every email.
type ReportRecipients struct {
	// Groups, e.g. [[snapp-box, snapp-box-ai], [snapppay]].
	Groups [][]string `yaml:"groups"`
	Others []string   `yaml:"others"`
	Cc     []string   `yaml:"cc"`
}

// Schedules configures user-defined recurring queries. Each one costs an LLM
// run plus MCP calls every time it fires, so the limits are the important part.
type Schedules struct {
	// Enabled turns the feature on (default false).
	Enabled bool `yaml:"enabled"`
	// Path persists schedules across restarts (put it on the PVC).
	Path string `yaml:"path"`
	// PerUser caps schedules per user (default 5).
	PerUser int `yaml:"perUser"`
	// Total caps schedules across all users (default 500).
	Total int `yaml:"total"`
	// MinInterval is the shortest cadence a user may ask for (default 4h).
	// Total/MinInterval is the worst-case scheduled load, so raising Total or
	// lowering MinInterval without raising Concurrency makes schedules fire late.
	MinInterval string `yaml:"minInterval"`
	// Timezone is the IANA zone users' schedule times are expressed in, both
	// typed ("at 09:00") and displayed. Empty = the process zone, which in a
	// container is UTC — set it to where the users are or every time shown is
	// off by the UTC offset.
	Timezone string `yaml:"timezone"`
	// Concurrency caps simultaneous scheduled runs so they never crowd out
	// interactive users (default 2).
	Concurrency int `yaml:"concurrency"`
	// Timeout bounds one scheduled run (default 5m).
	Timeout string `yaml:"timeout"`
}

// Alerts configures investigating Alertmanager notifications posted in marked
// channels. Every investigation costs an LLM run plus MCP calls, and an alert
// storm is exactly when the cluster can least afford extra load, so the noise
// limits are the important part.
type Alerts struct {
	// Enabled turns the feature on (default false).
	Enabled bool `yaml:"enabled"`
	// Path persists which channels are marked (put it on the PVC).
	Path string `yaml:"path"`
	// Window buffers alerts before processing, so a burst becomes one batch
	// (default 1m).
	Window string `yaml:"window"`
	// Cooldown suppresses re-investigating the same alert. Alertmanager re-sends
	// a firing alert every repeat_interval; without this every repeat is a fresh
	// investigation (default 30m).
	Cooldown string `yaml:"cooldown"`
	// MaxPerWindow caps investigations per batch; the rest are listed, not
	// investigated (default 3).
	MaxPerWindow int `yaml:"maxPerWindow"`
	// MinSeverity is the least severe level worth investigating (default
	// "warning"). An alert whose severity is missing or unrecognised is always
	// investigated: silently dropping a team whose template differs is worse
	// than one extra investigation.
	MinSeverity string `yaml:"minSeverity"`
	// IgnoredAlerts are alert names never investigated (Watchdog and friends,
	// which fire forever by design).
	IgnoredAlerts []string `yaml:"ignoredAlerts"`
	// Concurrency caps simultaneous investigations (default 2).
	Concurrency int `yaml:"concurrency"`
	// Timeout bounds one investigation (default 5m).
	Timeout string `yaml:"timeout"`
}

// API is the optional HTTP query interface: the same enforced agent loop the
// Mattermost bot uses, reachable programmatically. Callers authenticate with
// their OWN OpenShift user or ServiceAccount token (verified by mcp-authz via
// TokenReview), so they can never see more than they can with `oc`.
type API struct {
	// Enabled turns the query API on (default false).
	Enabled bool `yaml:"enabled"`
	// Addr is the listen address (default :8081). Kept separate from the
	// health/metrics port so ingress and NetworkPolicy can differ.
	Addr string `yaml:"addr"`
	// Timeout bounds one query end to end (default 5m).
	Timeout string `yaml:"timeout"`
}

// Limits guards the bot against abuse from clients (rate + input size).
type Limits struct {
	// RatePerMin caps messages/minute per user (0 = unlimited). Default 20.
	RatePerMin int `yaml:"ratePerMin"`
	// RateBurst is the allowed short burst (default = RatePerMin).
	RateBurst int `yaml:"rateBurst"`
	// MaxQueryRunes rejects overly long messages (default 4000).
	MaxQueryRunes int `yaml:"maxQueryRunes"`
}

// Agent configures the in-bot MCP tool-calling loop: an
// Anthropic-style reasoning model drives the per-cluster MCP servers, and the
// bot enforces namespace scope on every tool result.
type Agent struct {
	LLM           LLM `yaml:"llm"`
	MaxIterations int `yaml:"maxIterations"` // default 8
	// Persona is the bot's identity + greeting/help behavior (SnappCloud default).
	Persona      string `yaml:"persona"`
	SystemPrompt string `yaml:"systemPrompt"` // optional; overrides the built-in default
	// FallbackLLM is an optional backup model. When the primary fails
	// repeatedly the bot serves from this one and returns to the primary on its
	// own. Empty = no failover.
	FallbackLLM FallbackLLM `yaml:"fallbackLLM"`
	// ToolGuidance is MCP tool-usage guidance ("skills") appended to every prompt.
	ToolGuidance string `yaml:"toolGuidance"`
	// ReviewUnattended re-checks scheduled and alert answers against their tool
	// results before posting (one extra model call). Unset = on.
	ReviewUnattended *bool `yaml:"reviewUnattended"`
	// ClusterNamePrefixes are stripped to give each cluster a short name.
	ClusterNamePrefixes []string `yaml:"clusterNamePrefixes"`
	// ReviewPrompt overrides the built-in review instruction.
	ReviewPrompt string         `yaml:"reviewPrompt"`
	Clusters     []AgentCluster `yaml:"clusters"`
	// GlobalServers are namespace-agnostic MCP servers (e.g. general docs)
	// available to every authorized user, not tied to a cluster or scope-filtered.
	GlobalServers []MCPServer         `yaml:"globalServers"`
	ToolRules     map[string]ToolRule `yaml:"toolRules"` // per-tool namespace-arg overrides
	// Budgets bound what one answer may consume. Raise them for heavier
	// investigations, together with the container's memory — and keep
	// conversationRunes inside the model's context window, or the endpoint
	// refuses the request outright. Zero means the built-in default.
	Budgets Budgets `yaml:"budgets"`
}

// Budgets bound one answer's consumption. resultRunes, roundRunes and
// filterBytes are memory bounds; conversationRunes is bounded by the MODEL's
// context window, which more memory does not enlarge.
type Budgets struct {
	ResultRunes int `yaml:"resultRunes"`
	// ResponseBytes caps ONE tool response at the transport, before it is
	// resident. It is the first line of defence for memory: everything below
	// only applies once the body has been read.
	ResponseBytes     int `yaml:"responseBytes"`
	RoundRunes        int `yaml:"roundRunes"`
	ConversationRunes int `yaml:"conversationRunes"`
	FilterBytes       int `yaml:"filterBytes"`
	// MaxTools caps how many tools one request may offer the model. An endpoint
	// that will not carry them all drops the tail silently, and the model then
	// reports that a cluster has no tools at all.
	MaxTools int `yaml:"maxTools"`
}

// LLM points at an Anthropic-style Messages endpoint (e.g. llm.snapp.tech).
type LLM struct {
	BaseURL   string `yaml:"baseURL"`
	APIKeyEnv string `yaml:"apiKeyEnv"`
	Model     string `yaml:"model"`
	MaxTokens int    `yaml:"maxTokens"` // default 8192
	Version   string `yaml:"version"`   // anthropic-version, default 2023-06-01
	Timeout   string `yaml:"timeout"`   // default 10m
}

// FallbackLLM configures the backup model and the failover circuit breaker.
// Only Model is required — everything else inherits from agent.llm, so a second
// model on the same endpoint needs a single line.
type FallbackLLM struct {
	Model string `yaml:"model"` // empty = failover disabled
	// Optional overrides; default to the primary's values.
	BaseURL   string `yaml:"baseURL"`
	APIKeyEnv string `yaml:"apiKeyEnv"`
	MaxTokens int    `yaml:"maxTokens"`
	Version   string `yaml:"version"`
	Timeout   string `yaml:"timeout"`
	// FailureThreshold is how many consecutive primary failures switch traffic
	// to the backup (default 3).
	FailureThreshold int `yaml:"failureThreshold"`
	// CooldownPeriod is how long the backup serves before the primary is probed
	// again (default 5m).
	CooldownPeriod string `yaml:"cooldownPeriod"`
}

// AgentCluster is one cluster's MCP servers. Name MUST match the mcp-authz
// region name (scope key). Alias is a short tool-name prefix.
type AgentCluster struct {
	Name  string `yaml:"name"`
	Alias string `yaml:"alias"`
	// Names are other names this cluster goes by (alert labels, datasource names,
	// shorthand). The configured name, alias and unprefixed name always match.
	Names   []string    `yaml:"names"`
	Servers []MCPServer `yaml:"servers"`
}

// MCPServer is one MCP endpoint. AuthHeaderEnv names an env var holding the full
// Authorization header value (e.g. "Basic ...") — empty for no auth. Name is an
// optional label.
type MCPServer struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
	// URLEnv reads the URL from an environment variable instead of this file.
	// Use it when the URL itself is a credential — some MCP endpoints carry a
	// capability token in their path — so it lives in the Secret, not in Git.
	// Takes precedence over URL.
	URLEnv        string `yaml:"urlEnv"`
	AuthHeaderEnv string `yaml:"authHeaderEnv"`
	// AllowTools, when set, is the only set of tools the bot lists or calls from
	// this server — a second control for servers exposing write tools.
	AllowTools []string `yaml:"allowTools"`
	// ClusterAdminOnly restricts a globalServer to callers who hold cluster-wide
	// access on at least one cluster. Its tools are not even listed for anyone
	// else, so the model cannot propose or name them. Ignored for per-cluster
	// servers, which are gated per tool by toolRules.
	ClusterAdminOnly bool `yaml:"clusterAdminOnly"`
	// Alias groups a globalServer's tools under a tool-name tag (default "docs").
	// Global servers sharing an alias are merged; distinct aliases are exposed as
	// separate [alias] tool groups. Ignored for per-cluster servers.
	Alias string `yaml:"alias"`
	// SelfAuthorized marks a trusted, identity-aware server (e.g. argocd-mcp): the
	// caller's identity is forwarded as the X-Remote-User header AND all of the
	// server's tools authorize the caller themselves, so the bot skips its
	// namespace enforcement/filtering and returns their results unfiltered
	// (trusting the server the same way it trusts mcp-authz). Off by default.
	SelfAuthorized bool `yaml:"selfAuthorized"`
	// Unscoped: every user authorized on the cluster sees this server's results in
	// full (no enforcement, pinning or filtering). allowTools and clusterAdminOnly
	// still apply. Off by default.
	Unscoped bool `yaml:"unscoped"`
}

// ToolRule overrides where a tool's namespace(s) live (default: arg "namespace",
// plain). Format is "plain" or "slash" (namespace/name).
type ToolRule struct {
	NamespaceArgs    []string `yaml:"namespaceArgs"`
	Format           string   `yaml:"format"`
	RequireNamespace bool     `yaml:"requireNamespace"`
	// ClusterAdminOnly gates a cluster-infrastructure tool (nodes, BGP, agent
	// status) to callers with cluster-wide access; their results are returned
	// unfiltered.
	ClusterAdminOnly bool `yaml:"clusterAdminOnly"`
	// PromQLArgs name arguments carrying a PromQL expression. Those arguments
	// are rewritten before the call so every selector is pinned to the caller's
	// namespaces — a metrics result cannot be filtered afterwards, because an
	// aggregating query returns numbers with no namespace on them.
	PromQLArgs []string `yaml:"promqlArgs"`
	// Priority orders a server's tools when the tool list is trimmed to
	// maxTools: higher goes first. A trimmed tool stays reachable via load_tools.
	Priority int `yaml:"priority"`
	// RequiresApproval: the tool changes something (e.g. starts a debug pod),
	// so it runs only after the user approved that use in the thread.
	RequiresApproval bool `yaml:"requiresApproval"`
}

// Mattermost configures the bot's Mattermost connection.
type Mattermost struct {
	URL         string            `yaml:"url"`
	TokenEnv    string            `yaml:"tokenEnv"`
	IdentityMap map[string]string `yaml:"identityMap"`
	// RequireMention: answer channel messages only when @-mentioned (DMs always
	// answered). Default true.
	RequireMention *bool `yaml:"requireMention"`
}

func (m Mattermost) requireMention() bool { return m.RequireMention == nil || *m.RequireMention }

// Memory configures per-thread conversation memory.
type Memory struct {
	// ConversationTTL keeps a thread/DM's memory alive for this long after its
	// last message (default 1h). "0" disables memory.
	ConversationTTL string `yaml:"conversationTTL"`
	// MemoryPath persists the per-thread transcript to this file so users can
	// continue past conversations across bot restarts. Empty = in-memory only.
	// Put it on a PVC.
	MemoryPath string `yaml:"memoryPath"`
}

// Authz configures how the bot reaches the per-region mcp-authz APIs.
type Authz struct {
	// TokenEnv names the env var holding the bearer token presented to every
	// mcp-authz instance (shared secret).
	TokenEnv string `yaml:"tokenEnv"`
	// CacheTTL caches each user's aggregated scope for this long (default 5m).
	CacheTTL string `yaml:"cacheTTL"`
	// Timeout per region call (default 10s).
	Timeout string `yaml:"timeout"`
	// Regions are the mcp-authz endpoints, one per cluster. Region name is the
	// contract with agent.clusters[].name (per-cluster MCP tool group).
	Regions []Region `yaml:"regions"`
}

// Region is one cluster's mcp-authz endpoint.
type Region struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
}

// Load reads, parses, defaults, and validates a config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Agent.MaxIterations <= 0 {
		c.Agent.MaxIterations = 8
	}
	if c.Agent.LLM.APIKeyEnv == "" {
		c.Agent.LLM.APIKeyEnv = "LLM_API_KEY"
	}
	if c.Agent.LLM.MaxTokens <= 0 {
		c.Agent.LLM.MaxTokens = 8192
	}
	if c.Mattermost.TokenEnv == "" {
		c.Mattermost.TokenEnv = "MATTERMOST_TOKEN"
	}
	if c.Memory.ConversationTTL == "" {
		c.Memory.ConversationTTL = "1h"
	}
	if c.Authz.TokenEnv == "" {
		c.Authz.TokenEnv = "MCP_AUTHZ_TOKEN"
	}
	if c.Mail.PasswordEnv == "" {
		c.Mail.PasswordEnv = "MAIL_PASSWORD"
	}
	if c.UnusedPVCs.Schedule == "" {
		c.UnusedPVCs.Schedule = "biweekly on saturdays at 06:00"
	}
	if c.UnusedPVCs.LabelTokenEnv == "" {
		c.UnusedPVCs.LabelTokenEnv = "UNUSED_PVC_LABEL_TOKEN"
	}
	if c.Authz.CacheTTL == "" {
		c.Authz.CacheTTL = "5m"
	}
	if c.Authz.Timeout == "" {
		c.Authz.Timeout = "30s"
	}
	if c.Limits.RatePerMin == 0 {
		c.Limits.RatePerMin = 20
	}
	if c.API.Addr == "" {
		c.API.Addr = ":8081"
	}
}

func (c *Config) validate() error {
	if strings.TrimSpace(c.Mattermost.URL) == "" {
		return fmt.Errorf("mattermost.url is required")
	}
	if strings.TrimSpace(c.Agent.LLM.BaseURL) == "" || strings.TrimSpace(c.Agent.LLM.Model) == "" {
		return fmt.Errorf("agent.llm.baseURL and agent.llm.model are required")
	}
	if c.AIon != nil {
		if !c.API.Enabled {
			return fmt.Errorf("aionOAuth requires api.enabled")
		}
		if err := c.AIon.Validate(); err != nil {
			return err
		}
	}
	if c.Pardis != nil {
		if err := c.Pardis.Validate(); err != nil {
			return err
		}
		if c.API.Enabled || c.Schedules.Enabled || c.Alerts.Enabled || c.BestPractice.Enabled || c.UnusedPVCs.Enabled || len(c.Agent.Clusters)+len(c.Agent.GlobalServers)+len(c.Authz.Regions) > 0 {
			return fmt.Errorf("pardisOAuth requires a dedicated DM bot with no shared MCPs, authz regions, API or unattended features")
		}
	}
	if len(c.Agent.Clusters) == 0 && c.Pardis == nil {
		return fmt.Errorf("agent.clusters must list at least one cluster with MCP servers")
	}
	if len(c.Authz.Regions) == 0 && c.Pardis == nil {
		return fmt.Errorf("authz.regions must list at least one mcp-authz endpoint")
	}
	seen := map[string]bool{}
	for i, r := range c.Authz.Regions {
		if strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.URL) == "" {
			return fmt.Errorf("authz.regions[%d]: name and url are required", i)
		}
		if seen[r.Name] {
			return fmt.Errorf("authz.regions: duplicate region name %q", r.Name)
		}
		seen[r.Name] = true
	}
	if c.BestPractice.Enabled && strings.TrimSpace(c.BestPractice.AdminChannel) == "" {
		return fmt.Errorf("bestPractice.adminChannel is required: previews wait there for a cloud admin's approval")
	}
	if (c.BestPractice.Enabled || c.UnusedPVCs.Enabled) && (strings.TrimSpace(c.Mail.Host) == "" || strings.TrimSpace(c.Mail.From) == "") {
		return fmt.Errorf("mail.host and mail.from are required when report emails are enabled")
	}
	if c.UnusedPVCs.Enabled {
		pvc := c.UnusedPVCs
		if strings.TrimSpace(pvc.Path) == "" {
			return fmt.Errorf("unusedPVCs.path is required for the timer state")
		}
		for _, path := range []string{c.BestPractice.Path, c.Schedules.Path, c.Alerts.Path, c.Memory.MemoryPath} {
			if path != "" && filepath.Clean(path) == filepath.Clean(pvc.Path) {
				return fmt.Errorf("unusedPVCs.path must be a separate state file")
			}
		}
		if strings.TrimSpace(c.Mail.Host) != "" && strings.TrimSpace(pvc.AdminChannel) == "" && strings.TrimSpace(c.BestPractice.AdminChannel) == "" {
			return fmt.Errorf("unusedPVCs.adminChannel (or bestPractice.adminChannel) is required when report emails are enabled")
		}
	}
	return nil
}

// RequireMention reports whether channel messages must @-mention the bot.
func (c *Config) RequireMention() bool { return c.Mattermost.requireMention() }
