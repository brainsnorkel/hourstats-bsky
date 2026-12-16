package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/christophergentle/hourstats-bsky/internal/alerts"
	"github.com/christophergentle/hourstats-bsky/internal/client"
	"github.com/christophergentle/hourstats-bsky/internal/jetstream"
	"github.com/christophergentle/hourstats-bsky/internal/stats"
	"github.com/christophergentle/hourstats-bsky/internal/statsapi"
	"github.com/christophergentle/hourstats-bsky/internal/store"
	"github.com/christophergentle/hourstats-bsky/internal/topics"
)

// alertEvaluationBudget bounds one alert evaluation: two small reads and, at
// most, one webhook POST. It is wider than the POST's own 10s timeout so a slow
// webhook does not cut the reads short, and far narrower than the 30-minute
// snapshot interval so evaluations cannot pile up.
const alertEvaluationBudget = 30 * time.Second

// rateLimitEventBudget bounds how long the bluesky_rate_limited insert waits
// for the write pool's one connection. The rate-limit observer makes it from
// inside a Bluesky call, between the retry's deadline check and its sleep, so
// anything longer delays the retry and eats the 20 s deadline reserve the
// wrapper keeps. It does not bound SQLite's own busy wait when another
// connection holds the write lock (a TRUNCATE checkpoint, an operator's
// sqlite3 session): the busy handler does not see the context.
const rateLimitEventBudget = 2 * time.Second

// alertOffenders converts the consumer's per-account breakdown into the alert
// package's own copy of it. The two structs are deliberately separate: the
// alert package states its inputs itself so its tests can, and so it never
// depends on the consumer.
func alertOffenders(o jetstream.Offenders) alerts.Offenders {
	return alerts.Offenders{
		Since:  o.Since,
		Stale:  alertDIDCounts(o.Stale),
		Capped: alertDIDCounts(o.Capped),
		Denied: alertDIDCounts(o.Denied),
	}
}

func alertDIDCounts(counts []jetstream.DIDCount) []alerts.DIDCount {
	if len(counts) == 0 {
		return nil
	}
	out := make([]alerts.DIDCount, 0, len(counts))
	for _, c := range counts {
		out = append(out, alerts.DIDCount{DID: c.DID, Count: c.Count})
	}
	return out
}

func main() {
	// Taken before the store opens and RunStartupMaintenance runs (minutes on
	// prod): the weekly guard must be armed to the moment the process started.
	startedAt := time.Now()
	profile := envOr("HOURSTATS_PROFILE", "staging")
	dataDir := envOr("DATA_DIR", "/data")
	handle := os.Getenv("BLUESKY_HANDLE")
	password := os.Getenv("BLUESKY_PASSWORD")
	dryRun := envBool("DRY_RUN", false)
	analysisMinutes := envInt("ANALYSIS_INTERVAL_MINUTES", 30)
	analysisOffsetMinutes := envInt("ANALYSIS_OFFSET_MINUTES", 0)
	backupRetainDays := envInt("BACKUP_RETAIN_DAYS", 1)

	s3BackupBucket := os.Getenv("S3_BACKUP_BUCKET")
	s3BackupRegion := envOr("S3_BACKUP_REGION", "us-west-2")
	s3BackupKeyID := os.Getenv("AWS_ACCESS_KEY_ID")
	s3BackupSecret := os.Getenv("AWS_SECRET_ACCESS_KEY")

	trendingEnabled := envBool("TRENDING_ENABLED", false)
	geminiAPIKey := os.Getenv("GOOGLE_AI_API_KEY")
	geminiModel := envOr("GEMINI_MODEL", "gemini-3.8-flash")
	geminiFallbackModel := envOr("GROUP_FALLBACK_MODEL", "gemini-3.5-flash-lite")
	topicsOfflineFallback := envBool("TOPICS_OFFLINE_FALLBACK", false)
	groupingTotalTimeout := time.Duration(envInt("GROUPING_TOTAL_TIMEOUT_SECONDS", int(topics.DefaultGroupingTotalTimeout/time.Second))) * time.Second

	healthChartHours := envInt("HEALTH_CHART_HOURS", 6)
	healthChartMemoryLimitMB := envInt("HEALTH_CHART_MEMORY_LIMIT_MB", 512)
	walCheckpointThresholdMB := envInt("WAL_CHECKPOINT_THRESHOLD_MB", 50)
	reportsEnabled := envBool("REPORTS_ENABLED", false)
	startupWeekly, startupMonthly, startupPreview, unknownReports := parseStartupReports(envOr("REPORTS_RUN_AT_STARTUP", ""))
	if len(unknownReports) > 0 {
		slog.Warn("REPORTS_RUN_AT_STARTUP has unknown job names, ignoring them", "names", unknownReports)
	}

	if trendingEnabled && geminiAPIKey == "" {
		slog.Error("TRENDING_ENABLED=true but GOOGLE_AI_API_KEY is empty, disabling trending")
		trendingEnabled = false
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	slog.Info("hourstats starting",
		"profile", profile,
		"data_dir", dataDir,
		"dry_run", dryRun,
		"analysis_minutes", analysisMinutes,
		"pid", os.Getpid(),
	)
	jobCycleWait = jobCycleWaitFor(sharedHydrationBudget(analysisMinutes).Timeout)

	if handle == "" || password == "" {
		slog.Error("BLUESKY_HANDLE and BLUESKY_PASSWORD must be set")
		os.Exit(1)
	}

	dbPath := fmt.Sprintf("%s/hourstats-%s.db", dataDir, profile)
	db, err := store.New(dbPath)
	if err != nil {
		slog.Error("failed to open database", "path", dbPath, "error", err)
		os.Exit(1)
	}
	// Deliberately not `defer db.Close()`: the store must outlive the write
	// flusher drain and the consumer's cursor persist. runShutdown closes it
	// last, and the signal branch is main's only return path.
	slog.Info("database opened", "path", dbPath)
	recordFirehoseCountCutover(context.Background(), db, time.Now())
	recordScorerV2Cutover(context.Background(), db, time.Now())

	if err := db.RunStartupMaintenance(context.Background()); err != nil {
		slog.Warn("startup maintenance failed", "error", err)
	}

	// Initialize stats collector
	collector := stats.New(db, dbPath)
	if err := collector.LogEvent(context.Background(), "app_start", fmt.Sprintf("profile=%s pid=%d", profile, os.Getpid())); err != nil {
		slog.Warn("failed to log app_start event", "error", err)
	}

	// Record schedule intervals so the stats API can compute next-anticipated times.
	_ = db.SetKeyValue(context.Background(), "schedule_sentiment_minutes", strconv.Itoa(analysisMinutes))
	_ = db.SetKeyValue(context.Background(), "schedule_daily_quote_hour", "0")
	_ = db.SetKeyValue(context.Background(), "schedule_yearly_hour", "1")
	if trendingEnabled {
		_ = db.SetKeyValue(context.Background(), "schedule_trending_with_sentiment", "true")
	}
	// Seeded here, not in the daily job, so a Sunday deploy still reports the
	// week that ends that night (see armWeeklyReportGuard).
	if reportsEnabled {
		armWeeklyReportGuard(context.Background(), db, startedAt)
	}

	// Start stats HTTP API
	statsPort := 9111
	if p := os.Getenv("STATS_PORT"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil {
			statsPort = parsed
		}
	}
	statsServer := statsapi.New(db, statsPort, statsapi.HealthChartConfig{
		Hours:         healthChartHours,
		MemoryLimitMB: healthChartMemoryLimitMB,
	})

	// Alert thresholds are read once; the state is shared with the API so
	// /stats/health reports the same evaluation the notifier acted on.
	// The cycle-duration threshold defaults to the hydration timeout plus the
	// cycle reserve, so it follows HYDRATION_TIMEOUT_MINUTES.
	alertBase := alerts.DefaultThresholds()
	alertBase.CycleSeconds = sharedHydrationBudget(analysisMinutes).CycleAlertSeconds
	alertThresholds := alerts.ThresholdsFromEnvWith(alertBase)
	alertState := alerts.NewState()
	alertNotifier := alerts.NewNotifier(profile, os.Getenv("ALERT_DISCORD_WEBHOOK_URL"), nil)
	alertNotifier.SetMention(os.Getenv("ALERT_DISCORD_MENTION"))
	statsServer.SetAlertState(alertState)
	slog.Info("alert thresholds configured",
		"capped_posts", alertThresholds.CappedPostsPerSnapshot,
		"stale_posts", alertThresholds.StalePostsPerSnapshot,
		"reconnects_per_hour", alertThresholds.ReconnectsPerHour,
		"cycle_seconds", alertThresholds.CycleSeconds,
		"rss_pct", alertThresholds.RSSPct,
		"total_memory_mb", alertThresholds.TotalMemoryMB,
		"discord", os.Getenv("ALERT_DISCORD_WEBHOOK_URL") != "",
	)

	if err := statsServer.Start(); err != nil {
		slog.Error("failed to start stats API", "error", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The denylist is published before anything that could post: the consumer
	// refreshes it on its own schedule, but a startup report runs ahead of its
	// first dial and the feature gate reads the same list.
	publishDenyList(ctx, db)

	// One resolver for the whole process, so an author's content visibility
	// declaration is read once a day rather than once per surface that
	// considers featuring them. Every feature gate is built from it.
	visibilityResolver = client.NewVisibilityResolver(nil, nil, 0)

	// Every HTTP 429 a Bluesky client draws, retried or not, is recorded with
	// the limiter's headers. Set before any ticker can fire: each client copies
	// the observer when it is built. It is called synchronously from inside the
	// posting call, which hands it no context, so the write is detached from
	// ctx and its wait for the write pool is bounded by rateLimitEventBudget:
	// an insert parked behind the flusher would delay the retry and eat the
	// wrapper's 20 s deadline reserve. Losing the row costs little, since the
	// "bluesky rate limited" log line carries the same fields.
	client.SetRateLimitObserver(func(hit client.RateLimitHit) {
		eventCtx, cancelEvent := context.WithTimeout(context.WithoutCancel(ctx), rateLimitEventBudget)
		defer cancelEvent()
		_ = collector.LogEvent(eventCtx, "bluesky_rate_limited", hit.Details())
	})

	// The OOM killer takes the process between two samples and leaves nothing
	// behind. The guard writes a heap profile and a goroutine dump beside the
	// database before that point, and cancels the cycle rather than let the
	// kernel end the process. Its evidence lands on the persistent volume, so
	// it survives the restart.
	memoryGuard := newMemGuardFromEnv(dataDir)
	if memoryGuard != nil {
		// Detached from ctx so the row still lands during shutdown, but
		// bounded: the write pool's busy timeout is 30s, and a guard event
		// that parks for it delays the heap profile behind it.
		logGuardEvent := func(eventType string, s memSample) {
			eventCtx, cancelEvent := context.WithTimeout(context.WithoutCancel(ctx), memGuardEventBudget)
			defer cancelEvent()
			_ = collector.LogEvent(eventCtx, eventType, s.eventDetails())
		}
		memoryGuard.OnWarn = func(s memSample) { logGuardEvent("memory_guard_warn", s) }
		memoryGuard.OnTrip = func(s memSample) { logGuardEvent("memory_guard_trip", s) }
	}
	// The daily job only warns: aborting a backup or an aggregation partway
	// costs more than the peak it would save.
	dailyMemoryGuard := memoryGuard.warnOnly()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	writeCh := make(chan store.PendingWrite, 50000)
	collector.SetWriteChannelFunc(func() int { return len(writeCh) })

	// Both goroutines write through the store, so shutdown must wait for them
	// to return before closing it.
	flusherDone := make(chan struct{})
	go func() {
		defer close(flusherDone)
		runWriteFlusher(ctx, db, writeCh, collector)
	}()

	activeConsumer := &consumerHandle{}
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		runJetstream(ctx, db, trendingEnabled, collector, writeCh, activeConsumer)
	}()

	// Wall-clock aligned tickers: fire at clean UTC clock boundaries
	// so that deploys/restarts don't shift the schedule.
	analysisCh := newWallClockTicker(time.Duration(analysisMinutes)*time.Minute, time.Duration(analysisOffsetMinutes)*time.Minute)
	backupCh := newWallClockTicker(24*time.Hour, 0)
	yearlyPostCh := newDailyTickerAtHour(1)

	var topicAnalyzer *topics.Analyzer
	if trendingEnabled {
		topicAnalyzer = topics.NewAnalyzer(db, geminiAPIKey, geminiModel, geminiFallbackModel)
		// Budget exhaustion silently degrades grouping and exemplar validation,
		// so record it where the stats API can surface it.
		topicAnalyzer.SetBudgetExhaustedHandler(func(dailyCalls int) {
			_ = collector.LogEvent(context.Background(), "gemini_budget_exhausted",
				fmt.Sprintf("daily_calls=%d", dailyCalls))
		})
		// A topic published without an exemplar is a deliberate
		// correctness-over-coverage trade; record each one so the rate is
		// visible.
		topicAnalyzer.SetExemplarDroppedHandler(func(topic string, candidates int) {
			_ = collector.LogEvent(context.Background(), "exemplar_dropped",
				fmt.Sprintf("topic=%q candidates=%d", topic, candidates))
		})
		topicAnalyzer.SetOfflineFallback(topicsOfflineFallback)
		topicAnalyzer.SetGroupingTotalTimeout(groupingTotalTimeout)
		// Detached so a grouping failure is still recorded when the memory
		// guard has cancelled the cycle's context.
		topicAnalyzer.SetEventLogger(func(ctx context.Context, eventType, details string) {
			_ = collector.LogEvent(context.WithoutCancel(ctx), eventType, details)
		})
		slog.Info("trending topics enabled (runs with sentiment cycle)", "model", geminiModel, "fallback_model", geminiFallbackModel,
			"offline_fallback", topicsOfflineFallback, "grouping_total_timeout", groupingTotalTimeout.String())
	}

	var s3Cfg *store.S3BackupConfig
	if s3BackupBucket != "" && s3BackupKeyID != "" && s3BackupSecret != "" {
		s3Cfg = &store.S3BackupConfig{
			Bucket:          s3BackupBucket,
			Region:          s3BackupRegion,
			AccessKeyID:     s3BackupKeyID,
			SecretAccessKey: s3BackupSecret,
			Profile:         profile,
		}
		slog.Info("s3 backup enabled", "bucket", s3BackupBucket, "region", s3BackupRegion)
	}

	statsSnapshotCh := newWallClockTicker(30*time.Minute, 0)

	// A nil channel never fires, so the startup report run only exists when
	// asked for. It is how staging exercises the reports without waiting for
	// a Monday or the 1st; the key_value guards and DRY_RUN still apply to the
	// reports. "preview" posts the weekly preview to Discord, not Bluesky, so
	// DRY_RUN does not gate it; an unset webhook leaves it in the log.
	var reportsStartupCh <-chan time.Time
	previewTarget := weeklyPreviewTarget{Profile: profile, DBPath: dbPath}
	switch {
	case reportsEnabled && (startupWeekly || startupMonthly || startupPreview):
		reportsStartupCh = time.After(reportsStartupDelay)
		slog.Info("reports: startup run scheduled",
			"weekly", startupWeekly, "monthly", startupMonthly, "preview", startupPreview, "delay", reportsStartupDelay)
	case startupWeekly || startupMonthly || startupPreview:
		slog.Warn("REPORTS_RUN_AT_STARTUP is set but REPORTS_ENABLED is false, ignoring")
	}

	// stallThreshold is the quiet period after which the firehose connection is
	// treated as dead and forcibly reconnected.
	const stallThreshold = 5 * time.Minute

	stallCheckTicker := time.NewTicker(5 * time.Minute)
	defer stallCheckTicker.Stop()
	// stallPrevReconnects is the consumer's reconnect count at the previous
	// stall check, so a stall event can say how hard it is trying.
	stallPrevReconnects := collector.ReconnectCount()

	walCheckpointTicker := time.NewTicker(5 * time.Minute)
	defer walCheckpointTicker.Stop()

	runBackup(db, dataDir, profile, backupRetainDays, s3Cfg)

	// Everything long-running is dispatched off this loop so that the WAL
	// checkpoint, stats snapshot and stall-detection tickers keep firing, and
	// SIGTERM is still read, during the minutes a cycle or daily job takes.
	// cycles guards the analysis cycle; jobs guards the daily and yearly work,
	// which also must not overlap each other — rendering the 365-day chart
	// beside a daily aggregation is a peak-RSS risk on a 1GB VM.
	cycles := &cycleGuard{}
	jobs := &cycleGuard{}

	slog.Info("scheduler started, wall-clock aligned",
		"analysis_every", fmt.Sprintf("%dm", analysisMinutes),
		"backup_every", "24h",
	)

	for {
		select {
		case sig := <-sigCh:
			slog.Info("received signal, shutting down", "signal", sig)
			runShutdown(shutdownHooks{
				Cancel:       cancel,
				WaitFlusher:  func(d time.Duration) bool { return waitClosed(flusherDone, d) },
				WaitConsumer: func(d time.Duration) bool { return waitClosed(consumerDone, d) },
				// ctx is already cancelled by this point, so these waits use a
				// live context: they are bounded by their own budgets.
				WaitCycle: func(d time.Duration) bool { return cycles.Wait(context.Background(), d) },
				WaitJob:   func(d time.Duration) bool { return jobs.Wait(context.Background(), d) },
				Snapshot: func() {
					snapCtx, snapCancel := context.WithTimeout(context.Background(), shutdownSnapshotBudget)
					defer snapCancel()
					if err := collector.TakeSnapshot(snapCtx); err != nil {
						slog.Warn("final stats snapshot failed", "error", err)
					}
				},
				StopStatsAPI: func() {
					apiCtx, apiCancel := context.WithTimeout(context.Background(), shutdownStatsAPIBudget)
					defer apiCancel()
					if err := statsServer.Shutdown(apiCtx); err != nil {
						slog.Warn("stats API shutdown error", "error", err)
					}
				},
				CloseStore: db.Close,
			})
			return

		case <-analysisCh:
			started := cycles.TryStart(func() {
				runAnalysisCycle(ctx, db, handle, password, dryRun, analysisMinutes, collector, topicAnalyzer, memoryGuard)
			})
			if !started {
				slog.Error("analysis cycle still running at next tick, skipping this interval",
					"analysis_minutes", analysisMinutes)
				_ = collector.LogEvent(ctx, "cycle_overlap_skipped",
					fmt.Sprintf("interval_minutes=%d", analysisMinutes))
			}

		case <-backupCh:
			// The daily aggregate must include the final cycle of the day
			// (prod runs cycles at :55, this branch at 00:00), so the job waits
			// for an in-flight cycle — inside its own goroutine, so this loop
			// keeps serving SIGTERM and the tickers meanwhile.
			started := startAfterCycle(ctx, jobs, cycles, "daily", jobCycleWait, func() {
				// The sampler is stopped and its peak recorded even if a daily
				// step panics.
				stopDailyMemSampler := startMemSamplerWithOptions(ctx, 500*time.Millisecond, "daily", defaultMemSchedule, memSamplerOptions{
					Guard: dailyMemoryGuard,
					OnCheckpoint: func(s memSample) {
						_ = collector.LogEvent(context.WithoutCancel(ctx), "cycle_memory_tick", s.eventDetails())
					},
				})
				defer func() {
					peak := stopDailyMemSampler()
					// LogEvent already warns on failure. Detach from ctx so the
					// write still lands during shutdown.
					_ = collector.LogEvent(context.WithoutCancel(ctx), "cycle_memory_peak", peak.eventDetails("daily"))
				}()

				runBackup(db, dataDir, profile, backupRetainDays, s3Cfg)
				runDailyAggregation(ctx, db)
				// Rollups run before the quote reply so a posting failure
				// never costs the day's report inputs.
				runReportRollups(ctx, db, time.Now())
				runDailyTopPostQuote(ctx, db, handle, password, dryRun)
				if time.Now().UTC().Weekday() == time.Sunday {
					if err := db.RunVacuum(ctx); err != nil {
						slog.Error("weekly vacuum failed", "error", err)
					}
				}
				// Runs daily; the guard key makes it a no-op until a new
				// complete week exists, so a skipped Monday is caught up
				// the next night instead of lost.
				if reportsEnabled {
					runWeeklyReport(ctx, db, handle, password, dryRun, time.Now(), collector)
				}
				// Sunday: preview the week that ends tonight to Discord, so
				// the operator can seed the guard before Monday's post.
				if reportsEnabled && time.Now().UTC().Weekday() == time.Sunday {
					runWeeklyReportPreview(ctx, db, alertNotifier, collector, previewTarget, time.Now())
				}
			})
			if !started {
				slog.Error("background job still running at daily tick, skipping daily cycle")
				_ = collector.LogEvent(ctx, "job_overlap_skipped", "job=daily")
			}

		case <-yearlyPostCh:
			// Rendering the 365-day chart beside a running analysis cycle
			// stacks two memory peaks on a VM that has already OOMed.
			started := startAfterCycle(ctx, jobs, cycles, "yearly", jobCycleWait, func() {
				runYearlyPosting(ctx, db, handle, password, dryRun)
				// Fires daily; the guard key makes it a no-op until a new
				// complete month exists, so a skipped 1st is caught up.
				if reportsEnabled {
					runMonthlyReport(ctx, db, handle, password, dryRun, time.Now())
				}
			})
			if !started {
				slog.Error("background job still running at yearly tick, skipping yearly posting")
				_ = collector.LogEvent(ctx, "job_overlap_skipped", "job=yearly")
			}

		case <-reportsStartupCh:
			started := startAfterCycle(ctx, jobs, cycles, "reports-startup", jobCycleWait, func() {
				now := time.Now()
				runReportRollups(ctx, db, now)
				if startupWeekly {
					runWeeklyReport(ctx, db, handle, password, dryRun, now, collector)
				}
				if startupMonthly {
					runMonthlyReport(ctx, db, handle, password, dryRun, now)
				}
				if startupPreview {
					runWeeklyReportPreview(ctx, db, alertNotifier, collector, previewTarget, now)
				}
			})
			if !started {
				slog.Error("background job still running, skipping startup report run")
				_ = collector.LogEvent(ctx, "job_overlap_skipped", "job=reports-startup")
			}

		case <-statsSnapshotCh:
			if err := collector.TakeSnapshot(ctx); err != nil {
				slog.Error("stats snapshot failed", "error", err)
			}
			// Evaluated off the loop: the reads and a webhook POST must not
			// delay the next tick, and the budget is its own.
			go func(report alerts.ConsumerReport) {
				alertCtx, alertCancel := context.WithTimeout(context.WithoutCancel(ctx), alertEvaluationBudget)
				defer alertCancel()
				alerts.Run(alertCtx, db, report, alertThresholds, alertState, alertNotifier)
			}(alerts.ConsumerReport{
				Reconnects: collector.ReconnectCount(),
				Offenders:  alertOffenders(collector.Offenders()),
			})

		case <-stallCheckTicker.C:
			reconnects := collector.ReconnectCount()
			reconnectsSinceLast := reconnects - stallPrevReconnects
			if reconnectsSinceLast < 0 {
				// A restarted consumer starts its count again from zero.
				reconnectsSinceLast = reconnects
			}
			stallPrevReconnects = reconnects

			lastPost := collector.LastPostReceived()
			if !lastPost.IsZero() {
				sinceLastPost := time.Since(lastPost)
				if sinceLastPost > stallThreshold {
					// Read the state before forcing: afterwards the closed
					// connection would read as connected=false. forced=false
					// with connected=false means the consumer was already in
					// its dial/backoff loop, not that the detector failed.
					state, _ := activeConsumer.state()
					// Logging alone left a black-holed connection in place;
					// drop it so the consumer's reconnect path takes over.
					forced := activeConsumer.forceReconnect()
					msg := "jetstream stall detected: no posts received recently"
					switch {
					case !state.Connected && reconnectsSinceLast > 0:
						msg = "jetstream stall: consumer is reconnecting and the stream is not coming back"
					case state.Connected && forced:
						msg = "jetstream stall: forced a reconnect of a silent connection"
					}
					lastErr, lastErrAge := "none", "-"
					if state.LastError != "" {
						lastErr = state.LastError
						lastErrAge = state.LastErrorAge.Truncate(time.Second).String()
					}
					slog.Warn(msg,
						"last_post_age", sinceLastPost.Round(time.Second),
						"connected", state.Connected,
						"forced_reconnect", forced,
						"reconnects_since_last_check", reconnectsSinceLast,
						"endpoint", endpointHost(state.Endpoint),
						"protocol", state.Protocol,
						"last_error", lastErr,
						"last_error_age", lastErrAge,
						"firehose_total", collector.GetFirehoseCount(),
					)
					_ = collector.LogEvent(ctx, "stall_detected",
						stallEventDetails(sinceLastPost, state, forced, reconnectsSinceLast))
				}
			}

		case <-walCheckpointTicker.C:
			result := db.RunWALCheckpoint(ctx, int64(walCheckpointThresholdMB)*1024*1024)
			if result.Escalated {
				status := "incomplete"
				if result.Completed {
					status = "complete"
				}
				_ = collector.LogEvent(ctx, "wal_pressure_checkpoint",
					fmt.Sprintf("before=%dMB after=%dMB status=%s",
						result.WALBefore/(1024*1024), result.WALAfter/(1024*1024), status))
			}
		}
	}
}
