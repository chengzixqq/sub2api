//go:build wireinject
// +build wireinject

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/server"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/google/wire"
	"github.com/redis/go-redis/v9"
)

type Application struct {
	Server        *http.Server
	PromptAudit   *securityaudit.PromptService
	PluginManager *service.PluginManager
	Shutdown      *shutdownComponents
	Cleanup       func()
}

func initializeApplication(buildInfo handler.BuildInfo) (*Application, error) {
	wire.Build(
		// Infrastructure layer ProviderSets
		config.ProviderSet,

		// Business layer ProviderSets
		repository.ProviderSet,
		service.ProviderSet,
		securityaudit.ProviderSet,
		payment.ProviderSet,
		middleware.ProviderSet,
		handler.ProviderSet,

		// Server layer ProviderSet
		server.ProviderSet,

		// Privacy client factory for OpenAI training opt-out
		providePrivacyClientFactory,

		// BuildInfo provider
		provideServiceBuildInfo,
		providePluginHostInfo,

		// Cleanup function provider
		provideBillingSpoolDirectory,
		provideShutdownComponents,
		provideCleanup,
		provideCleanupFunction,

		// Application struct
		wire.Struct(new(Application), "Server", "PromptAudit", "PluginManager", "Shutdown", "Cleanup"),
	)
	return nil, nil
}

func providePrivacyClientFactory() service.PrivacyClientFactory {
	return repository.CreatePrivacyReqClient
}

func provideServiceBuildInfo(buildInfo handler.BuildInfo) service.BuildInfo {
	return service.BuildInfo{
		Version:   buildInfo.Version,
		BuildType: buildInfo.BuildType,
	}
}

func providePluginHostInfo(buildInfo handler.BuildInfo) service.PluginHostInfo {
	return service.PluginHostInfo{
		Version:   buildInfo.Version,
		BuildType: buildInfo.BuildType,
	}
}

func provideCleanup(
	cfg *config.Config,
	entClient *ent.Client,
	rdb *redis.Client,
	timingWheel *service.TimingWheelService,
	opsMetricsCollector *service.OpsMetricsCollector,
	opsAggregation *service.OpsAggregationService,
	opsAlertEvaluator *service.OpsAlertEvaluatorService,
	opsCleanup *service.OpsCleanupService,
	opsScheduledReport *service.OpsScheduledReportService,
	opsSystemLogSink *service.OpsSystemLogSink,
	opsService *service.OpsService,
	opsIngressReject *service.OpsIngressRejectAggregator,
	alignmentHits *service.AlignmentHitRecorder,
	apiKeyService *service.APIKeyService,
	authCacheInvalidationWorker *service.AuthCacheInvalidationWorker,
	schedulerSnapshot *service.SchedulerSnapshotService,
	tokenRefresh *service.TokenRefreshService,
	accountExpiry *service.AccountExpiryService,
	cnProviderBalanceCheck *service.CNProviderBalanceCheckService,
	codexVersionSync *service.OpenAICodexVersionSyncService,
	claudeCodeVersionSync *service.ClaudeCodeVersionSyncService,
	proxyExpiry *service.ProxyExpiryService,
	subscriptionExpiry *service.SubscriptionExpiryService,
	usageCleanup *service.UsageCleanupService,
	idempotencyCleanup *service.IdempotencyCleanupService,
	geminiCachedContent *service.GeminiCachedContentService,
	batchImageCleanup *service.BatchImageCleanupService,
	batchImageWorker *service.BatchImageWorkerRuntime,
	pricing *service.PricingService,
	emailQueue *service.EmailQueueService,
	balanceNotify *service.BalanceNotifyService,
	digestSessions *service.DigestSessionStore,
	subscriptionService *service.SubscriptionService,
	oauth *service.OAuthService,
	openaiOAuth *service.OpenAIOAuthService,
	geminiOAuth *service.GeminiOAuthService,
	antigravityOAuth *service.AntigravityOAuthService,
	grokOAuth *service.GrokOAuthService,
	openAIGateway *service.OpenAIGatewayService,
	scheduledTestRunner *service.ScheduledTestRunnerService,
	backupSvc *service.BackupService,
	paymentOrderExpiry *service.PaymentOrderExpiryService,
	channelMonitorRunner *service.ChannelMonitorRunner,
	channelMonitorV2Aggregator *service.ChannelMonitorV2Aggregator,
	channelMonitorCollector *service.ChannelMonitorCollector,
	channelMonitorProbe *service.ChannelMonitorProbeService,
	upstreamBillingProbe *service.UpstreamBillingProbeService,
	ollamaCloudUsage *service.OllamaCloudUsageService,
	opencodeGoUsage *service.OpenCodeGoUsageService,
	auditLog *service.AuditLogService,
	openAIAutoReset *service.OpenAIQuotaAutoResetService,
	promptAudit *securityaudit.PromptService,
	pluginManager *service.PluginManager,
	pushDispatcher *service.PushDispatcherService,
) *cleanupPlan {
	cleanupTimeout := 10 * time.Second
	if cfg != nil && cfg.Server.Shutdown.CleanupTimeoutSeconds > 0 {
		cleanupTimeout = time.Duration(cfg.Server.Shutdown.CleanupTimeoutSeconds) * time.Second
	}
	var applicationContext context.Context

	type cleanupStep struct {
		name string
		fn   func() error
	}

	// 应用层清理步骤可并行执行，基础设施资源（Redis/Ent）最后按顺序关闭。
	parallelSteps := []cleanupStep{
		{"AlignmentHitRecorder", func() error { alignmentHits.Stop(); return nil }},
		{"ChannelMonitorProbe", func() error {
			if channelMonitorProbe != nil {
				channelMonitorProbe.Stop()
			}
			return nil
		}},
		{"DigestSessionStore", func() error {
			if digestSessions != nil {
				digestSessions.Close()
			}
			return nil
		}},
		{"BalanceNotifyService", func() error {
			if balanceNotify != nil {
				balanceNotify.Stop()
			}
			return nil
		}},
		{"PluginManager", func() error {
			if pluginManager != nil {
				pluginManager.Stop()
			}
			return nil
		}},
		{"OpenAIQuotaAutoResetService", func() error {
			if openAIAutoReset != nil {
				openAIAutoReset.Stop()
			}
			return nil
		}},
		{"OpsIngressRejectAggregator", func() error {
			if opsIngressReject != nil {
				opsIngressReject.Stop()
			}
			return nil
		}},
		{"AuthCacheInvalidationWorker", func() error {
			if authCacheInvalidationWorker != nil {
				authCacheInvalidationWorker.Stop()
			}
			return nil
		}},
		{"AuthCacheInvalidationSubscriber", func() error {
			if apiKeyService != nil {
				apiKeyService.StopAuthCacheInvalidationSubscriber()
			}
			return nil
		}},
		{"OpsRuntimeSettingsRefresh", func() error {
			if opsService != nil {
				opsService.StopRuntimeSettingsRefresh()
			}
			return nil
		}},
		{"PromptAuditService", func() error {
			if promptAudit != nil {
				return promptAudit.Shutdown(applicationContext)
			}
			return nil
		}},
		{"OpsScheduledReportService", func() error {
			if opsScheduledReport != nil {
				opsScheduledReport.Stop()
			}
			return nil
		}},
		{"OpsCleanupService", func() error {
			if opsCleanup != nil {
				opsCleanup.Stop()
			}
			return nil
		}},
		{"OpsSystemLogSink", func() error {
			if opsSystemLogSink != nil {
				opsSystemLogSink.Stop()
			}
			return nil
		}},
		{"AuditLogService", func() error {
			if auditLog != nil {
				auditLog.Stop()
			}
			return nil
		}},
		{"OpsAlertEvaluatorService", func() error {
			if opsAlertEvaluator != nil {
				opsAlertEvaluator.Stop()
			}
			return nil
		}},
		{"PushDispatcherService", func() error {
			if pushDispatcher != nil {
				pushDispatcher.Stop()
			}
			return nil
		}},
		{"OpsAggregationService", func() error {
			if opsAggregation != nil {
				opsAggregation.Stop()
			}
			return nil
		}},
		{"OpsMetricsCollector", func() error {
			if opsMetricsCollector != nil {
				opsMetricsCollector.Stop()
			}
			return nil
		}},
		{"SchedulerSnapshotService", func() error {
			if schedulerSnapshot != nil {
				schedulerSnapshot.Stop()
			}
			return nil
		}},
		{"UsageCleanupService", func() error {
			if usageCleanup != nil {
				usageCleanup.Stop()
			}
			return nil
		}},
		{"IdempotencyCleanupService", func() error {
			if idempotencyCleanup != nil {
				idempotencyCleanup.Stop()
			}
			return nil
		}},
		{"GeminiCachedContentService", func() error {
			if geminiCachedContent != nil {
				geminiCachedContent.Stop()
			}
			return nil
		}},
		{"BatchImageCleanupService", func() error {
			if batchImageCleanup != nil {
				batchImageCleanup.Stop()
			}
			return nil
		}},
		{"BatchImageWorkerRuntime", func() error {
			if batchImageWorker != nil {
				batchImageWorker.Stop()
			}
			return nil
		}},
		{"TokenRefreshService", func() error {
			tokenRefresh.Stop()
			return nil
		}},
		{"AccountExpiryService", func() error {
			accountExpiry.Stop()
			return nil
		}},
		{"CNProviderBalanceCheckService", func() error {
			if cnProviderBalanceCheck != nil {
				cnProviderBalanceCheck.Stop()
			}
			return nil
		}},
		{"OpenAICodexVersionSyncService", func() error {
			codexVersionSync.Stop()
			return nil
		}},
		{"ClaudeCodeVersionSyncService", func() error {
			claudeCodeVersionSync.Stop()
			return nil
		}},
		{"ProxyExpiryService", func() error {
			proxyExpiry.Stop()
			return nil
		}},
		{"SubscriptionExpiryService", func() error {
			subscriptionExpiry.Stop()
			return nil
		}},
		{"SubscriptionService", func() error {
			if subscriptionService != nil {
				subscriptionService.Stop()
			}
			return nil
		}},
		{"PricingService", func() error {
			pricing.Stop()
			return nil
		}},
		{"EmailQueueService", func() error {
			emailQueue.Stop()
			return nil
		}},
		{"OAuthService", func() error {
			oauth.Stop()
			return nil
		}},
		{"OpenAIOAuthService", func() error {
			openaiOAuth.Stop()
			return nil
		}},
		{"GeminiOAuthService", func() error {
			geminiOAuth.Stop()
			return nil
		}},
		{"AntigravityOAuthService", func() error {
			antigravityOAuth.Stop()
			return nil
		}},
		{"GrokOAuthService", func() error {
			if grokOAuth != nil {
				grokOAuth.Stop()
			}
			return nil
		}},
		{"OpenAIWSPool", func() error {
			if openAIGateway != nil {
				openAIGateway.CloseOpenAIWSPool()
			}
			return nil
		}},
		{"ScheduledTestRunnerService", func() error {
			if scheduledTestRunner != nil {
				scheduledTestRunner.Stop()
			}
			return nil
		}},
		{"BackupService", func() error {
			if backupSvc != nil {
				backupSvc.Stop()
			}
			return nil
		}},
		{"PaymentOrderExpiryService", func() error {
			if paymentOrderExpiry != nil {
				paymentOrderExpiry.Stop()
			}
			return nil
		}},
		{"ChannelMonitorV2Aggregator", func() error {
			if channelMonitorV2Aggregator != nil {
				channelMonitorV2Aggregator.Stop()
			}
			return nil
		}},
		{"ChannelMonitorCollector", func() error {
			if channelMonitorCollector != nil {
				return channelMonitorCollector.Stop(applicationContext)
			}
			return nil
		}},
		{"ChannelMonitorRunner", func() error {
			if channelMonitorRunner != nil {
				channelMonitorRunner.Stop()
			}
			return nil
		}},
		{"UpstreamBillingProbeService", func() error {
			if upstreamBillingProbe != nil {
				upstreamBillingProbe.Stop()
			}
			return nil
		}},
		{"OllamaCloudUsageService", func() error {
			if ollamaCloudUsage != nil {
				ollamaCloudUsage.Stop()
			}
			return nil
		}},
		{"OpenCodeGoUsageService", func() error {
			if opencodeGoUsage != nil {
				opencodeGoUsage.Stop()
			}
			return nil
		}},
	}

	infraSteps := []cleanupStep{
		{"Redis", func() error {
			if rdb == nil {
				return nil
			}
			return rdb.Close()
		}},
		{"Ent", func() error {
			if entClient == nil {
				return nil
			}
			return entClient.Close()
		}},
	}

	runParallel := func(steps []cleanupStep) error {
		failures := make([]error, len(steps))
		var wg sync.WaitGroup
		for i := range steps {
			step := steps[i]
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := step.fn(); err != nil {
					failures[i] = fmt.Errorf("%s: %w", step.name, err)
					log.Printf("[Cleanup] %s failed: %v", step.name, err)
					return
				}
				log.Printf("[Cleanup] %s succeeded", step.name)
			}()
		}
		wg.Wait()
		return errors.Join(failures...)
	}

	runSequential := func(steps []cleanupStep) error {
		var failures []error
		for i := range steps {
			step := steps[i]
			if err := step.fn(); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", step.name, err))
				log.Printf("[Cleanup] %s failed: %v", step.name, err)
				continue
			}
			log.Printf("[Cleanup] %s succeeded", step.name)
		}
		return errors.Join(failures...)
	}

	var applicationErr error
	var applicationOnce sync.Once
	var timingWheelOnce sync.Once
	closeOnce := sync.OnceValue(func() error { return runSequential(infraSteps) })

	stopApplicationServices := func(ctx context.Context) error {
		applicationOnce.Do(func() {
			applicationContext = ctx
			applicationErr = runParallel(parallelSteps)
		})
		return applicationErr
	}
	stopTimingWheel := func(context.Context) error {
		timingWheelOnce.Do(func() {
			if timingWheel != nil {
				timingWheel.Stop()
			}
			log.Printf("[Cleanup] TimingWheelService succeeded")
		})
		return nil
	}
	closeInfrastructure := func(context.Context) error {
		return closeOnce()
	}
	cleanup := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()

		_ = stopApplicationServices(ctx)
		_ = stopTimingWheel(ctx)
		_ = closeInfrastructure(ctx)

		select {
		case <-ctx.Done():
			log.Printf("[Cleanup] Warning: cleanup timed out after %s", cleanupTimeout)
		default:
			log.Printf("[Cleanup] All cleanup steps completed")
		}
	})

	return &cleanupPlan{
		stopApplicationServices: stopApplicationServices,
		stopTimingWheel:         stopTimingWheel,
		closeInfrastructure:     closeInfrastructure,
		cleanup:                 cleanup,
	}
}

func provideCleanupFunction(cleanup *cleanupPlan) func() {
	if cleanup == nil {
		return func() {}
	}
	return cleanup.cleanup
}
