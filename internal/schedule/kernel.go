package schedule

import (
	backupjobs "github.com/kkz6/launch-go/internal/modules/backup/jobs"
	certjobs "github.com/kkz6/launch-go/internal/modules/certificate/jobs"
	dockerjobs "github.com/kkz6/launch-go/internal/modules/docker/jobs"
	gitjobs "github.com/kkz6/launch-go/internal/modules/git/jobs"
	serverjobs "github.com/kkz6/launch-go/internal/modules/server/jobs"
	sitejobs "github.com/kkz6/launch-go/internal/modules/site/jobs"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

// GetScheduledTasks returns all scheduled tasks for the application.
//
// This is the central place to define all cron jobs. Add new scheduled tasks here.
//
// Schedule helpers:
//   - EveryMinute(taskFn, opts...)   - Run every minute
//   - Every5Minutes(taskFn, opts...) - Run every 5 minutes
//   - Hourly(taskFn, opts...)        - Run every hour at :00
//   - Daily(taskFn, opts...)         - Run daily at midnight
//   - Weekly(taskFn, opts...)        - Run weekly on Sunday at midnight
//   - Monthly(taskFn, opts...)       - Run monthly on the 1st at midnight
//   - At(cron, taskFn, opts...)      - Run at custom cron schedule
//
// Task options:
//   - WithName("task-name")  - Set a name for logging (recommended)
//   - LowPriority()          - Run on "low" queue
//   - DefaultPriority()      - Run on "default" queue
//   - CriticalPriority()     - Run on "critical" queue
//   - WithMaxRetry(n)        - Set max retry attempts
func GetScheduledTasks() []queue.ScheduledTask {
	return []queue.ScheduledTask{
		EveryMinute(gitjobs.NewReconcileGitHubAccessTask, WithName("github-access-reconciliation"), DefaultPriority()),
		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Server Maintenance                          │
		// └─────────────────────────────────────────────────────────────────┘

		EveryMinute(serverjobs.NewPollServerRestartsTask, WithName("poll-server-restarts")),
		EveryMinute(serverjobs.NewReconcileInitialProvisioningTask, WithName("reconcile-initial-provisioning")),

		EveryMinute(serverjobs.NewPollSystemUpdatesTask,
			WithName("poll-system-updates"),
			LowPriority(),
		),

		// Clean up old metrics data (older than 7 days) - runs daily at 2 AM
		At("0 2 * * *", serverjobs.NewCleanupOldMetricsTask,
			WithName("cleanup-old-metrics"),
			LowPriority(),
		),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Backup Jobs                                 │
		// └─────────────────────────────────────────────────────────────────┘

		// Walk every enabled docker_database_backups row and dispatch a
		// run for each one whose cron expression fires this minute.
		// Mirrors dokploy's per-row scheduleJob() at the same 1-minute
		// resolution, just driven by a single poller instead of N
		// in-process timers. See poll_due_backups.go for the rationale.
		At("*/1 * * * *", dockerjobs.NewPollDueBackupsTask,
			WithName("docker-poll-due-backups"),
			LowPriority(),
		),

		At("*/1 * * * *", backupjobs.NewPollDueBackupsTask,
			WithName("server-poll-due-backups"),
			DefaultPriority(),
		),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Docker Deploys                              │
		// └─────────────────────────────────────────────────────────────────┘

		// End deploys no job is running any more (worker killed mid-deploy),
		// so the workload leaves "building" and the UI stops spinning. See
		// reap_stranded_deploys.go.
		At("*/5 * * * *", dockerjobs.NewReapStrandedDeploysTask,
			WithName("docker-reap-stranded-deploys"),
			LowPriority(),
		),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Application Schedules                       │
		// └─────────────────────────────────────────────────────────────────┘

		// Walk every enabled docker_application_schedules row each
		// minute and dispatch RunApplicationScheduleJob for any whose
		// cron expression fires now. Mirrors dokploy's initSchedules()
		// re-arm pass but spread across every minute, so a freshly-
		// created schedule fires within at most a minute without
		// restarting the worker (and container restart / rebuild is
		// transparent — the runner resolves the current container at
		// dispatch time, not at registration time).
		At("*/1 * * * *", dockerjobs.NewPollDueSchedulesTask,
			WithName("docker-poll-due-schedules"),
			LowPriority(),
		),

		// Example: Prune old backups - runs daily at 3 AM
		// At("0 3 * * *", backupjobs.NewPruneOldBackupsTask,
		//     WithName("prune-old-backups"),
		//     LowPriority(),
		// ),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Load Balancer Health Checks                 │
		// └─────────────────────────────────────────────────────────────────┘

		// Poll all LB backend health endpoints every minute
		At("*/1 * * * *", serverjobs.NewCheckLBBackendHealthTask,
			WithName("check-lb-backend-health"),
		),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Daemon & Queue Status Sync                  │
		// └─────────────────────────────────────────────────────────────────┘

		// Sync daemon status for all connected servers - runs daily at midnight
		Daily(serverjobs.NewSyncAllDaemonsTask,
			WithName("sync-all-daemons"),
			LowPriority(),
		),

		// Sync queue status for all sites on connected servers - runs daily at midnight
		Daily(sitejobs.NewSyncAllQueuesTask,
			WithName("sync-all-queues"),
			LowPriority(),
		),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Server Connectivity Checks                  │
		// └─────────────────────────────────────────────────────────────────┘

		// Check connectivity for servers not updated in the last week - runs daily at midnight
		Daily(serverjobs.NewCheckAllConnectivityTask,
			WithName("check-all-connectivity"),
			LowPriority(),
		),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Cloud Provider Image Validation             │
		// └─────────────────────────────────────────────────────────────────┘

		// Walks every connected cloud-provider account and confirms each
		// configured OS image is still live. Catches retired DO snapshot
		// IDs and similar before they break customer provisioning. Logs +
		// Sentry-alerts on failures. Runs daily at 04:30 UTC — off the
		// midnight peak so it doesn't compete with daemon/queue syncs.
		At("30 4 * * *", serverjobs.NewValidateProviderImagesTask,
			WithName("validate-provider-images"),
			LowPriority(),
		),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Site Health Checks                          │
		// └─────────────────────────────────────────────────────────────────┘

		// Example: Check site uptime
		// Every5Minutes(sitejobs.NewCheckSiteHealthTask,
		//     WithName("check-site-health"),
		// ),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Billing & Subscriptions                     │
		// └─────────────────────────────────────────────────────────────────┘

		// Example: Sync subscription status with payment provider
		// Daily(billingjobs.NewSyncSubscriptionsTask,
		//     WithName("sync-subscriptions"),
		// ),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     SSL Certificates                            │
		// └─────────────────────────────────────────────────────────────────┘

		// Daily walk over the stored_certificates library — emits a
		// certificate.expiring_soon event for every cert whose
		// not_after lies inside the next 30 days. Drives the dashboard
		// "N certificates expire in the next 30 days" banner and the
		// in-app alert listings. See
		// internal/modules/certificate/jobs/warn_expiring.go for the
		// rationale on a daily walk vs per-cert scheduling.
		Daily(certjobs.NewWarnExpiringCertificatesTask,
			WithName("certificate-warn-expiring"),
			LowPriority(),
		),

		// ┌─────────────────────────────────────────────────────────────────┐
		// │                     Notifications                                │
		// └─────────────────────────────────────────────────────────────────┘

		// Example: Send daily digest - weekdays at 9 AM
		// At("0 9 * * 1-5", notificationjobs.NewSendDailyDigestTask,
		//     WithName("send-daily-digest"),
		// ),
	}
}

// GetValidScheduledTasks returns only successfully initialized tasks.
// Use this instead of GetScheduledTasks if you want to silently skip failed tasks.
func GetValidScheduledTasks() []queue.ScheduledTask {
	tasks := GetScheduledTasks()
	valid := make([]queue.ScheduledTask, 0, len(tasks))

	for _, t := range tasks {
		if t.Task != nil {
			valid = append(valid, t)
		}
	}

	return valid
}
