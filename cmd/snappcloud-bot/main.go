// Command snappcloud-bot is the SnappCloud Mattermost bot. It listens on the
// Mattermost WebSocket, resolves the user's SSO identity, authorizes the query
// via the per-region mcp-authz APIs (it holds no cluster credentials), and runs
// the in-bot MCP agent that drives the per-cluster MCP servers under namespace
// enforcement.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	// Embed the IANA database: the scratch-style runtime image has no
	// /usr/share/zoneinfo, so schedules.timezone would fail to load without it.
	_ "time/tzdata"

	"github.com/snapp-incubator/snappcloud-bot/internal/agent"
	"github.com/snapp-incubator/snappcloud-bot/internal/alerts"
	"github.com/snapp-incubator/snappcloud-bot/internal/api"
	"github.com/snapp-incubator/snappcloud-bot/internal/authzclient"
	"github.com/snapp-incubator/snappcloud-bot/internal/bestpractice"
	"github.com/snapp-incubator/snappcloud-bot/internal/bot"
	"github.com/snapp-incubator/snappcloud-bot/internal/botoauth"
	"github.com/snapp-incubator/snappcloud-bot/internal/brain"
	"github.com/snapp-incubator/snappcloud-bot/internal/config"
	"github.com/snapp-incubator/snappcloud-bot/internal/llm"
	"github.com/snapp-incubator/snappcloud-bot/internal/mail"
	"github.com/snapp-incubator/snappcloud-bot/internal/mattermost"
	"github.com/snapp-incubator/snappcloud-bot/internal/mcp"
	"github.com/snapp-incubator/snappcloud-bot/internal/metrics"
	"github.com/snapp-incubator/snappcloud-bot/internal/schedule"
	"github.com/snapp-incubator/snappcloud-bot/internal/unusedpvc"
	"github.com/snapp-incubator/snappcloud-bot/internal/version"
)

func main() {
	var (
		configPath  string
		addr        string
		logLevel    string
		showVersion bool
	)
	flag.StringVar(&configPath, "config", "/etc/snappcloud-bot/config.yaml", "Path to config file")
	flag.StringVar(&addr, "addr", ":8080", "Health/readiness HTTP listen address")
	flag.StringVar(&logLevel, "log-level", "info", "Log level: debug, info, warn, error")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Println(version.String())
		return
	}

	log := newLogger(logLevel)
	if err := run(configPath, addr, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(configPath, addr string, log *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}

	mmToken := os.Getenv(cfg.Mattermost.TokenEnv)
	if mmToken == "" {
		return fmt.Errorf("mattermost token env %q is empty", cfg.Mattermost.TokenEnv)
	}
	llmKey := os.Getenv(cfg.Agent.LLM.APIKeyEnv)
	if llmKey == "" {
		return fmt.Errorf("llm api key env %q is empty", cfg.Agent.LLM.APIKeyEnv)
	}
	authzToken := os.Getenv(cfg.Authz.TokenEnv)

	timeout, err := time.ParseDuration(cfg.Authz.Timeout)
	if err != nil {
		return fmt.Errorf("parse authz.timeout: %w", err)
	}
	ttl, err := time.ParseDuration(cfg.Authz.CacheTTL)
	if err != nil {
		return fmt.Errorf("parse authz.cacheTTL: %w", err)
	}
	convTTL, err := time.ParseDuration(cfg.Memory.ConversationTTL)
	if err != nil {
		return fmt.Errorf("parse memory.conversationTTL: %w", err)
	}

	regions := make([]authzclient.Region, 0, len(cfg.Authz.Regions))
	names := make([]string, 0, len(cfg.Authz.Regions))
	for _, r := range cfg.Authz.Regions {
		regions = append(regions, authzclient.Region{Name: r.Name, URL: r.URL})
		names = append(names, r.Name)
	}
	clusterNames := make([]string, 0, len(cfg.Agent.Clusters))
	for _, c := range cfg.Agent.Clusters {
		clusterNames = append(clusterNames, c.Name)
	}
	// Create the metric series up front so dashboards show 0 rather than "No
	// data" before the first message.
	metrics.Init(clusterNames, names)

	authzBase := authzclient.New(regions, authzToken, timeout, log)
	resolver := authzclient.NewCachedResolver(authzBase, ttl)
	log.Info("authz ready", "regions", names, "cacheTTL", ttl)

	theBrain, err := buildBrain(cfg, llmKey, authzBase, log)
	if err != nil {
		return err
	}

	// The transport cap follows the container's memory rather than the build.
	mcp.SetMaxResponseBytes(int64(cfg.Agent.Budgets.ResponseBytes))

	mm := mattermost.NewClient(cfg.Mattermost.URL, mmToken)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if cr, ok := resolver.(*authzclient.CachedResolver); ok {
		go cr.StartSweeper(ctx)
	}

	me, err := mm.Me(ctx)
	if err != nil {
		return fmt.Errorf("mattermost auth (check token/url): %w", err)
	}
	log.Info("connected to mattermost", "bot", me.Username, "id", me.ID)

	// User-defined recurring queries. The store is created before the service
	// because the service implements the runner's Answerer.
	// schedules.timezone is where users are: schedule times and the
	// best-practice report's slot are both read and shown in it.
	loc := time.Local
	if cfg.Schedules.Timezone != "" {
		l, err := time.LoadLocation(cfg.Schedules.Timezone)
		if err != nil {
			return fmt.Errorf("parse schedules.timezone: %w", err)
		}
		loc = l
	}

	var schedStore *schedule.Store
	if cfg.Schedules.Enabled {
		// Zero means "use the store's default", which is where the real defaults
		// live — don't duplicate them here.
		var minInterval time.Duration
		if cfg.Schedules.MinInterval != "" {
			d, err := time.ParseDuration(cfg.Schedules.MinInterval)
			if err != nil {
				return fmt.Errorf("parse schedules.minInterval: %w", err)
			}
			minInterval = d
		}
		schedStore = schedule.NewStore(cfg.Schedules.Path, schedule.Limits{
			PerUser:     cfg.Schedules.PerUser,
			Total:       cfg.Schedules.Total,
			MinInterval: minInterval,
			Location:    loc,
		})
		total, owners := schedStore.Stats()
		metrics.Schedules.Set(float64(total))
		metrics.ScheduleOwners.Set(float64(owners))
		metrics.ScheduleLimit.Set(float64(schedStore.Limits().Total))
	}

	// Alert channels: Alertmanager notifications posted by a webhook are
	// investigated with the authorization of whoever marked the channel.
	var alertChannels *alerts.Channels
	var alertAgg *alerts.Aggregator
	if cfg.Alerts.Enabled {
		window, err := optDuration(cfg.Alerts.Window)
		if err != nil {
			return fmt.Errorf("parse alerts.window: %w", err)
		}
		cooldown, err := optDuration(cfg.Alerts.Cooldown)
		if err != nil {
			return fmt.Errorf("parse alerts.cooldown: %w", err)
		}
		alertChannels = alerts.NewChannels(cfg.Alerts.Path)
		alertAgg = alerts.NewAggregator(alerts.Limits{
			Window:        window,
			Cooldown:      cooldown,
			MaxPerWindow:  cfg.Alerts.MaxPerWindow,
			MinSeverity:   cfg.Alerts.MinSeverity,
			IgnoredAlerts: cfg.Alerts.IgnoredAlerts,
		})
		// One investigation per cluster per window.
		alertAgg.SetClusterKey(bot.AlertCluster(theBrain.ResolveCluster))
		metrics.AlertChannels.Set(float64(alertChannels.Count()))
	}

	// One limiter shared by Mattermost and the HTTP API: a caller cannot bypass
	// their budget by switching entrypoint.
	limiter := bot.NewRateLimiter(cfg.Limits.RatePerMin, cfg.Limits.RateBurst)

	schedTimeout := 5 * time.Minute
	if cfg.Schedules.Timeout != "" {
		d, err := time.ParseDuration(cfg.Schedules.Timeout)
		if err != nil {
			return fmt.Errorf("parse schedules.timeout: %w", err)
		}
		schedTimeout = d
	}

	var reportStore *bestpractice.Store
	var reportOpts *bot.ReportOptions
	var mailer *mail.Sender
	pvcPreviewEnabled := len(cfg.UnusedPVCs.Clusters) > 0 && cfg.Mail.Host != ""
	if cfg.BestPractice.Enabled || cfg.UnusedPVCs.Enabled || pvcPreviewEnabled {
		mailer, err = newMailer(cfg.Mail)
		if err != nil {
			return err
		}
	}
	if cfg.BestPractice.Enabled {
		bp := cfg.BestPractice
		expireAfter, err := optDuration(bp.ExpireAfter)
		if err != nil {
			return fmt.Errorf("parse bestPractice.expireAfter: %w", err)
		}
		for _, r := range bp.DisabledRules {
			if !slices.Contains(bestpractice.Rules, r) {
				return fmt.Errorf("bestPractice.disabledRules: unknown rule %q (known: %s)", r,
					strings.Join(bestpractice.Rules, ", "))
			}
		}
		var excludeNS []bestpractice.Selector
		for _, raw := range bp.ExcludeNamespaceSelectors {
			sel, err := bestpractice.ParseSelector(raw)
			if err != nil {
				return fmt.Errorf("bestPractice.excludeNamespaceSelectors: %w", err)
			}
			excludeNS = append(excludeNS, sel)
		}
		clusters := bp.Clusters
		if len(clusters) == 0 {
			clusters = theBrain.ClusterNames()
		}
		routing := bestpractice.Routing{Groups: bp.Recipients.Groups, Others: bp.Recipients.Others, Cc: bp.Recipients.Cc}
		if err := routing.Validate(); err != nil {
			return fmt.Errorf("bestPractice.recipients: %w", err)
		}
		sendInterval, err := optDuration(bp.SendInterval)
		if err != nil {
			return fmt.Errorf("parse bestPractice.sendInterval: %w", err)
		}
		reportStore = bestpractice.NewStore(bp.Path, expireAfter)
		reportOpts = &bot.ReportOptions{
			Store: reportStore,
			Collect: func(ctx context.Context) bestpractice.Inventory {
				return bestpractice.Collect(ctx, theBrain, clusters, bp.QuorumImages)
			},
			Rules: bestpractice.Options{
				ExcludeNamespaces: excludeNS,
				ExcludeTeams:      bp.ExcludeTeams,
				DisabledRules:     bp.DisabledRules,
			},
			AdminChannel: bp.AdminChannel,
			Messenger:    mm,
			Mailer:       mailer,
			Routing:      routing,
			Location:     loc,
			Docs:         bp.Docs,
			Pace:         sendInterval,
		}
	}
	pvcCfg, err := newPVCReports(cfg.UnusedPVCs, cfg.BestPractice.AdminChannel, mm, theBrain, mailer, loc, log)
	if err != nil {
		return err
	}
	var pvcOpts *bot.PVCReportOptions
	if pvcCfg != nil {
		pvcOpts = pvcCfg.opts
	}

	svc := bot.New(mm, theBrain, resolver, bot.Options{
		ConversationTTL: convTTL,
		MemoryPath:      cfg.Memory.MemoryPath,
		IdentityMap:     cfg.Mattermost.IdentityMap,
		BotUsername:     me.Username,
		RequireMention:  cfg.RequireMention(),
		RatePerMin:      cfg.Limits.RatePerMin,
		RateBurst:       cfg.Limits.RateBurst,
		MaxQueryRunes:   cfg.Limits.MaxQueryRunes,
		Limiter:         limiter,
		Schedules:       schedStore,
		AlertChannels:   alertChannels,
		AlertAggregator: alertAgg,
		Reports:         reportOpts,
		PVCReports:      pvcOpts,
	}, log)
	if o := cfg.Pardis; o != nil {
		transport, err := o.Transport()
		if err != nil {
			return err
		}
		defer transport.CloseIdleConnections()
		verify := func(ctx context.Context, token, email string) error {
			return brain.VerifyPardis(ctx, transport, o.Resource, token, email)
		}
		links, err := botoauth.NewLinks(ctx, *o, os.Getenv("PARDIS_OAUTH_STORAGE_KEY"), transport, verify)
		if err != nil {
			return err
		}
		svc.SetPardis(&bot.Pardis{Links: links, Verify: verify, TrustDirectoryEmail: o.TrustDirectoryEmail, Answer: func(ctx context.Context, token, user, question, history, reqID string) (string, error) {
			return theBrain.AnswerPardis(ctx, transport, o.Resource, token, user, question, history, reqID)
		}})
		mux := http.NewServeMux()
		mux.HandleFunc("GET /oauth/callback", links.Callback)
		mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		go serveAPI(ctx, cfg.API.Addr, mux, time.Minute, log)
	}
	go svc.StartSweeper(ctx)

	if schedStore != nil {
		runner := schedule.NewRunner(schedStore, svc, schedule.RunnerOptions{
			Concurrency: cfg.Schedules.Concurrency,
			Timeout:     schedTimeout,
		}, log)
		// A manual "run <id>" goes through the runner, so it shares the worker
		// pool, the timeout and the failure accounting with timed runs.
		svc.SetScheduleTrigger(runner.Trigger)
		go runner.Start(ctx)
		log.Info("schedules enabled", "stored", schedStore.Count(),
			"perUser", schedStore.Limits().PerUser, "total", schedStore.Limits().Total,
			"minInterval", schedStore.Limits().MinInterval, "timezone", schedStore.Location())
	}

	if alertAgg != nil {
		timeout, err := optDuration(cfg.Alerts.Timeout)
		if err != nil {
			return fmt.Errorf("parse alerts.timeout: %w", err)
		}
		runner := alerts.NewRunner(alertAgg, alertChannels, svc, alerts.RunnerOptions{
			Concurrency: cfg.Alerts.Concurrency,
			Timeout:     timeout,
		}, log)
		go runner.Start(ctx)
		lim := alertAgg.Limits()
		log.Info("alert channels enabled", "watched", alertChannels.Count(),
			"window", lim.Window, "cooldown", lim.Cooldown, "maxPerWindow", lim.MaxPerWindow,
			"minSeverity", lim.MinSeverity)
	}

	if reportStore != nil {
		bp := cfg.BestPractice
		slots, err := schedule.ParseSlots(bp.Schedule, loc)
		if err != nil {
			return fmt.Errorf("bestPractice.schedule: %w", err)
		}
		catchUp, err := optDuration(bp.CatchUp)
		if err != nil {
			return fmt.Errorf("parse bestPractice.catchUp: %w", err)
		}
		timeout, err := optDuration(bp.Timeout)
		if err != nil {
			return fmt.Errorf("parse bestPractice.timeout: %w", err)
		}
		runner := schedule.NewSlotRunner(reportStore, slots, svc.BuildReport, schedule.SlotRunnerOptions{
			Name:    "best-practice report",
			CatchUp: catchUp,
			Timeout: timeout,
			OnSkip:  svc.ReportSlotSkipped,
		}, log)
		svc.SetReportRunner(runner)
		go runner.Start(ctx)
		next, scheduled := runner.Next()
		log.Info("best-practice report enabled", "schedule", bp.Schedule, "scheduled", scheduled,
			"next", next, "adminChannel", bp.AdminChannel, "mail", cfg.Mail.Host,
			"groups", len(bp.Recipients.Groups), "others", len(bp.Recipients.Others), "cc", len(bp.Recipients.Cc))
	}
	if pvcCfg != nil {
		runner := pvcCfg.newRunner(svc)
		svc.SetPVCRunner(runner)
		go runner.Start(ctx)
		if next, ok := runner.Next(); ok {
			log.Info("unused PVC report enabled", "schedule", cfg.UnusedPVCs.Schedule, "next", next,
				"adminChannel", pvcCfg.adminChannel, "groups", len(pvcCfg.routing.Groups),
				"others", len(pvcCfg.routing.Others), "cc", len(pvcCfg.routing.Cc))
		}
	}

	go serveHealth(ctx, addr, log)

	if cfg.API.Enabled {
		apiTimeout := 5 * time.Minute
		if cfg.API.Timeout != "" {
			d, err := time.ParseDuration(cfg.API.Timeout)
			if err != nil {
				return fmt.Errorf("parse api.timeout: %w", err)
			}
			apiTimeout = d
		}
		h := api.New(theBrain, authzBase, limiter, api.Options{
			MaxQueryRunes: cfg.Limits.MaxQueryRunes,
			Timeout:       apiTimeout,
		}, log)
		mux := http.NewServeMux()
		h.Routes(mux)
		if cfg.AIon != nil {
			secret := os.Getenv("AION_INTROSPECTION_SECRET")
			if cfg.AIon.JWKSURL == "" && secret == "" {
				return fmt.Errorf("AION_INTROSPECTION_SECRET missing")
			}
			h.OAuthRoutes(mux, botoauth.Verifier{Config: *cfg.AIon, Secret: secret}, cfg.Mattermost.IdentityMap)
		}
		go serveAPI(ctx, cfg.API.Addr, mux, apiTimeout, log)
		log.Info("query API enabled", "addr", cfg.API.Addr, "timeout", apiTimeout)
	}

	log.Info("starting SnappCloud bot",
		"version", version.Version, "mattermost", cfg.Mattermost.URL)
	mm.Listen(ctx, me.ID, svc.OnPost, log)
	log.Info("shut down")
	return nil
}

// buildBrain constructs the in-bot agent orchestrator from config.
func buildBrain(cfg *config.Config, llmKey string, resolver agent.Resolver, log *slog.Logger) (*brain.Brain, error) {
	llmTimeout := 10 * time.Minute
	if cfg.Agent.LLM.Timeout != "" {
		d, err := time.ParseDuration(cfg.Agent.LLM.Timeout)
		if err != nil {
			return nil, fmt.Errorf("parse agent.llm.timeout: %w", err)
		}
		llmTimeout = d
	}

	// A named auth env var that is empty is misconfiguration (a server needing no
	// auth omits authHeaderEnv). Collect every offender so one restart names them all.
	var missingAuth []string
	resolveAuth := func(where, env string) string {
		if env == "" {
			return ""
		}
		v := os.Getenv(env)
		if v == "" {
			missingAuth = append(missingAuth, fmt.Sprintf("%s (%s)", env, where))
		}
		return v
	}

	clusters := make([]brain.Cluster, 0, len(cfg.Agent.Clusters))
	for _, c := range cfg.Agent.Clusters {
		servers := make([]brain.Server, 0, len(c.Servers))
		for _, s := range c.Servers {
			auth := resolveAuth(c.Name+" "+s.URL, s.AuthHeaderEnv)
			servers = append(servers, brain.Server{URL: s.URL, AuthHeader: auth,
				SelfAuthorized: s.SelfAuthorized, Unscoped: s.Unscoped, AllowTools: s.AllowTools})
		}
		clusters = append(clusters, brain.Cluster{Name: c.Name, Alias: c.Alias, Names: c.Names, Servers: servers})
	}

	rules := make(map[string]agent.ToolRule, len(cfg.Agent.ToolRules))
	for name, r := range cfg.Agent.ToolRules {
		f := agent.NSPlain
		if r.Format == "slash" {
			f = agent.NSSlash
		}
		rules[name] = agent.ToolRule{
			NamespaceArgs:    r.NamespaceArgs,
			Format:           f,
			RequireNamespace: r.RequireNamespace,
			ClusterAdminOnly: r.ClusterAdminOnly,
			PromQLArgs:       r.PromQLArgs,
			Priority:         r.Priority,
			RequiresApproval: r.RequiresApproval,
		}
	}

	globalServers := make([]brain.Server, 0, len(cfg.Agent.GlobalServers))
	for _, s := range cfg.Agent.GlobalServers {
		auth := resolveAuth("globalServer "+s.Alias, s.AuthHeaderEnv)
		url := s.URL
		if s.URLEnv != "" {
			// The URL is itself a credential (capability token in the path), so it
			// comes from the Secret. Missing = misconfiguration, not "no server":
			// starting without it would silently drop the tool group.
			url = os.Getenv(s.URLEnv)
			if url == "" {
				return nil, fmt.Errorf("globalServer %q: %s is empty", s.Alias, s.URLEnv)
			}
		}
		globalServers = append(globalServers, brain.Server{
			URL: url, AuthHeader: auth, Alias: s.Alias,
			ClusterAdminOnly: s.ClusterAdminOnly, AllowTools: s.AllowTools,
		})
	}

	if len(missingAuth) > 0 {
		return nil, fmt.Errorf("%d MCP server(s) name an auth env var that is empty or missing, "+
			"so the bot would send no Authorization header and the server would answer 403: %s. "+
			"Add these keys to snappcloud_bot.mcpAuth in the sops secret, or remove authHeaderEnv "+
			"from a server that needs no auth",
			len(missingAuth), strings.Join(missingAuth, "; "))
	}

	// Optional backup model: anything it does not set is inherited from the
	// primary, so a second model on the same endpoint is a one-line config.
	var fallback llm.Options
	fbOpts := llm.FailoverOptions{FailureThreshold: cfg.Agent.FallbackLLM.FailureThreshold}
	if fb := cfg.Agent.FallbackLLM; strings.TrimSpace(fb.Model) != "" {
		fbKey := llmKey
		if fb.APIKeyEnv != "" && fb.APIKeyEnv != cfg.Agent.LLM.APIKeyEnv {
			if v := os.Getenv(fb.APIKeyEnv); v != "" {
				fbKey = v
			} else {
				return nil, fmt.Errorf("fallback llm api key env %q is empty", fb.APIKeyEnv)
			}
		}
		fbTimeout := llmTimeout
		if fb.Timeout != "" {
			d, err := time.ParseDuration(fb.Timeout)
			if err != nil {
				return nil, fmt.Errorf("parse agent.fallbackLLM.timeout: %w", err)
			}
			fbTimeout = d
		}
		if fb.CooldownPeriod != "" {
			d, err := time.ParseDuration(fb.CooldownPeriod)
			if err != nil {
				return nil, fmt.Errorf("parse agent.fallbackLLM.cooldownPeriod: %w", err)
			}
			fbOpts.CooldownPeriod = d
		}
		fallback = llm.Options{
			BaseURL:   firstNonEmpty(fb.BaseURL, cfg.Agent.LLM.BaseURL),
			APIKey:    fbKey,
			Model:     fb.Model,
			MaxTokens: firstPositive(fb.MaxTokens, cfg.Agent.LLM.MaxTokens),
			Version:   firstNonEmpty(fb.Version, cfg.Agent.LLM.Version),
			Timeout:   fbTimeout,
		}
	}

	b := brain.New(brain.Options{
		LLM: llm.Options{
			BaseURL:   cfg.Agent.LLM.BaseURL,
			APIKey:    llmKey,
			Model:     cfg.Agent.LLM.Model,
			MaxTokens: cfg.Agent.LLM.MaxTokens,
			Version:   cfg.Agent.LLM.Version,
			Timeout:   llmTimeout,
		},
		FallbackLLM:   fallback,
		FailoverOpts:  fbOpts,
		MaxIter:       cfg.Agent.MaxIterations,
		Persona:       cfg.Agent.Persona,
		SystemPrompt:  cfg.Agent.SystemPrompt,
		ToolGuidance:  cfg.Agent.ToolGuidance,
		Clusters:      clusters,
		GlobalServers: globalServers,
		Rules:         rules,
		Budgets: agent.Budgets{
			ResultRunes:       cfg.Agent.Budgets.ResultRunes,
			RoundRunes:        cfg.Agent.Budgets.RoundRunes,
			ConversationRunes: cfg.Agent.Budgets.ConversationRunes,
			FilterBytes:       cfg.Agent.Budgets.FilterBytes,
			MaxTools:          cfg.Agent.Budgets.MaxTools,
		},
		MCPTimeout:          5 * time.Minute,
		Resolver:            resolver,
		ReviewUnattended:    cfg.Agent.ReviewUnattended == nil || *cfg.Agent.ReviewUnattended,
		ReviewPrompt:        cfg.Agent.ReviewPrompt,
		ClusterNamePrefixes: cfg.Agent.ClusterNamePrefixes,
	}, log)
	log.Info("agent ready", "model", cfg.Agent.LLM.Model, "clusters", len(clusters), "globalServers", len(globalServers), "maxIter", cfg.Agent.MaxIterations)
	return b, nil
}

// firstNonEmpty returns a if set, else b.
func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// firstPositive returns a if > 0, else b.
func firstPositive(a, b int) int {
	if a > 0 {
		return a
	}
	return b
}

// serveAPI runs the HTTP query interface until ctx is cancelled.
func serveAPI(ctx context.Context, addr string, mux *http.ServeMux, timeout time.Duration, log *slog.Logger) {
	hs := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		// A query runs the whole agent loop, so the write deadline must exceed it.
		WriteTimeout: timeout + time.Minute,
		IdleTimeout:  120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		_ = hs.Shutdown(sctx)
	}()
	if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error("query API server", "err", err)
	}
}

func serveHealth(ctx context.Context, addr string, log *slog.Logger) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", metrics.Handler())
	hs := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = hs.Shutdown(sctx)
	}()
	if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error("health server", "err", err)
	}
}

func newLogger(level string) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lv}))
}

// optDuration parses an optional duration string; empty means "use the default".
func optDuration(s string) (time.Duration, error) {
	if strings.TrimSpace(s) == "" {
		return 0, nil
	}
	return time.ParseDuration(s)
}

// newMailer builds the shared SMTP sender and checks credentials at startup.
func newMailer(c config.Mail) (*mail.Sender, error) {
	timeout, err := optDuration(c.Timeout)
	if err != nil {
		return nil, fmt.Errorf("parse mail.timeout: %w", err)
	}
	password := os.Getenv(c.PasswordEnv)
	if c.Username != "" && password == "" {
		return nil, fmt.Errorf("mail password env %q is empty", c.PasswordEnv)
	}
	return mail.New(mail.Config{Host: c.Host, Port: c.Port, Username: c.Username, Password: password,
		From: c.From, ReplyTo: c.ReplyTo, Timeout: timeout})
}

type pvcReports struct {
	store        *unusedpvc.Store
	slots        *schedule.Slots
	catchUp      time.Duration
	timeout      time.Duration
	adminChannel string
	routing      bestpractice.Routing
	opts         *bot.PVCReportOptions
	syncLabels   func(context.Context) map[string]string
	log          *slog.Logger
}

func (p *pvcReports) newRunner(svc *bot.Service) *schedule.SlotRunner {
	if p.opts != nil {
		return schedule.NewSlotRunner(p.store, p.slots, svc.BuildPVCReport, schedule.SlotRunnerOptions{
			Name:    "unused PVC report",
			CatchUp: p.catchUp,
			Timeout: p.timeout,
			OnSkip:  svc.PVCReportSlotSkipped,
		}, p.log)
	}
	return schedule.NewSlotRunner(p.store, p.slots, func(ctx context.Context) error {
		if errs := p.syncLabels(ctx); len(errs) > 0 {
			parts := make([]string, 0, len(errs))
			for _, c := range bestpractice.SortedKeys(errs) {
				parts = append(parts, fmt.Sprintf("%s: %s", c, errs[c]))
			}
			return errors.New(strings.Join(parts, "; "))
		}
		return nil
	}, schedule.SlotRunnerOptions{
		Name:    "unused PVC report",
		CatchUp: p.catchUp,
		Timeout: p.timeout,
	}, p.log)
}

func newPVCReports(c config.UnusedPVCs, defaultAdminChannel string, mm *mattermost.Client, b *brain.Brain, mailer *mail.Sender, loc *time.Location, log *slog.Logger) (*pvcReports, error) {
	if !c.Enabled && mailer == nil {
		return nil, nil
	}
	var (
		slots *schedule.Slots
		err   error
	)
	if c.Enabled {
		slots, err = schedule.ParseSlots(c.Schedule, loc)
		if err != nil {
			return nil, fmt.Errorf("unusedPVCs.schedule: %w", err)
		}
	}
	catchUp, err := optDuration(c.CatchUp)
	if err != nil {
		return nil, fmt.Errorf("parse unusedPVCs.catchUp: %w", err)
	}
	expireAfter, err := optDuration(c.ExpireAfter)
	if err != nil {
		return nil, fmt.Errorf("parse unusedPVCs.expireAfter: %w", err)
	}
	timeout := time.Hour
	if c.Timeout != "" {
		timeout, err = time.ParseDuration(c.Timeout)
		if err != nil || timeout <= 0 {
			return nil, fmt.Errorf("unusedPVCs.timeout must be a positive duration")
		}
	}
	pace := 15 * time.Second
	if c.SendInterval != "" {
		pace, err = time.ParseDuration(c.SendInterval)
		if err != nil || pace < 0 {
			return nil, fmt.Errorf("unusedPVCs.sendInterval must be a nonnegative duration")
		}
	}
	store, err := unusedpvc.NewStore(c.Path, expireAfter)
	if err != nil {
		return nil, fmt.Errorf("unusedPVCs.path: %w", err)
	}
	clusters, err := pvcReportClusters(c.Clusters, b.ClusterNames())
	if err != nil {
		return nil, err
	}
	routing := bestpractice.Routing{
		Groups: c.Recipients.Groups,
		Others: c.Recipients.Others,
		Cc:     mergeRecipients(c.Recipients.Cc, c.Cc),
	}
	if err := routing.Validate(); err != nil {
		return nil, fmt.Errorf("unusedPVCs.recipients: %w", err)
	}
	var labels *unusedpvc.Labeler
	if len(c.LabelEndpoints) > 0 {
		for cluster := range c.LabelEndpoints {
			if !slices.Contains(clusters, cluster) {
				return nil, fmt.Errorf("unusedPVCs.labelEndpoints: %q is outside the report's clusters", cluster)
			}
		}
		labels, err = unusedpvc.NewLabeler(c.LabelEndpoints, os.Getenv(c.LabelTokenEnv))
		if err != nil {
			return nil, fmt.Errorf("configure unused PVC labeling (%s): %w", c.LabelTokenEnv, err)
		}
	}
	syncLabels := func(ctx context.Context) map[string]string {
		return unusedpvc.SyncLabels(ctx, labels, clusters, log)
	}

	adminChannel := strings.TrimSpace(c.AdminChannel)
	if adminChannel == "" {
		adminChannel = strings.TrimSpace(defaultAdminChannel)
	}
	var opts *bot.PVCReportOptions
	if mailer != nil {
		if adminChannel == "" {
			return nil, fmt.Errorf("unusedPVCs.adminChannel (or bestPractice.adminChannel) is required when mail is configured")
		}
		opts = &bot.PVCReportOptions{
			Store:        store,
			Collect:      func(ctx context.Context) unusedpvc.Inventory { return unusedpvc.Collect(ctx, b, clusters) },
			SyncLabels:   syncLabels,
			Clusters:     clusters,
			AdminChannel: adminChannel,
			Messenger:    mm,
			Mailer:       mailer,
			Routing:      routing,
			Location:     loc,
			Pace:         pace,
		}
	}
	return &pvcReports{
		store:        store,
		slots:        slots,
		catchUp:      catchUp,
		timeout:      timeout,
		adminChannel: adminChannel,
		routing:      routing,
		opts:         opts,
		syncLabels:   syncLabels,
		log:          log,
	}, nil
}

func pvcReportClusters(configured, known []string) ([]string, error) {
	clusters := slices.Clone(configured)
	if len(clusters) == 0 {
		clusters = known
	}
	for _, name := range clusters {
		if !slices.Contains(known, name) {
			return nil, fmt.Errorf("unusedPVCs.clusters: unknown cluster %q", name)
		}
	}
	slices.Sort(clusters)
	clusters = slices.Compact(clusters)
	return clusters, nil
}

func mergeRecipients(primary, legacy []string) []string {
	out := slices.Clone(primary)
	for _, addr := range legacy {
		if !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}
	return out
}
