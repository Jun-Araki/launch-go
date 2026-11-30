package repositories

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"

	"gorm.io/gorm"

	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/site/formatter"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	"github.com/kkz6/launch-go/internal/modules/site/support"
	sitetypes "github.com/kkz6/launch-go/internal/modules/site/types"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

var artisanCommand = regexp.MustCompile(`(?:^|[;&|])\s*(?:exec\s+)?["']?(?:[^\s"';&|]*/)?php[0-9.]*["']?\s+["']?((?:[^\s"';&|]*/)?artisan)["']?\s+([a-z][a-z0-9:-]*)(?:$|[\s;&|<>])`)
var changeDirectory = regexp.MustCompile(`(?:^|[;&|])\s*cd\s+(?:"([^"]+)"|'([^']+)'|([^\s;&|]+))\s*(?:$|[;&|])`)

// LaravelResources identifies existing site configuration that the feature switches
// do not own. Values are the management tabs for those resources.
type LaravelResources map[string]string

func (r LaravelResources) CheckEnable(feature sitetypes.LaravelFeature) error {
	if _, ok := r[feature.String()]; ok {
		return fiberutil.Conflict(fmt.Sprintf("%s is already configured. Manage the existing resource first.", feature.Label()))
	}
	for _, conflict := range feature.ConflictsWith() {
		if _, ok := r[conflict.String()]; ok {
			return fiberutil.Conflict(fmt.Sprintf("%s is already configured. Manage it before enabling %s.", conflict.Label(), feature.Label()))
		}
	}
	return nil
}

func (r *SiteRepository) ManualLaravelResources(ctx context.Context, site *models.Site) (LaravelResources, error) {
	return FindManualLaravelResources(ctx, r.DB, site)
}

// FindManualLaravelResources can also read using an existing site transaction.
func FindManualLaravelResources(ctx context.Context, db *gorm.DB, site *models.Site) (LaravelResources, error) {
	found := make(LaravelResources)
	if !site.Type.IsLaravel() {
		return found, nil
	}
	db = db.WithContext(ctx)
	var queues []models.Queue
	if err := db.Where("site_id = ? AND server_id = ? AND team_id = ?", site.ID, site.ServerID, site.TeamID).Find(&queues).Error; err != nil {
		return nil, err
	}
	for _, queue := range queues {
		found.add(site, queue.ID, formatter.QueueCommand(&queue), "", true, "queues")
	}

	var crons []servermodels.Cron
	if err := db.Where("server_id = ? AND (site_id = ? OR site_id IS NULL OR site_id = '')", site.ServerID, site.ID).Find(&crons).Error; err != nil {
		return nil, err
	}
	for _, cron := range crons {
		found.add(site, cron.ID, cron.GetCommand(), "", cron.SiteID != nil && *cron.SiteID == site.ID, "scheduler")
	}

	var daemons []servermodels.Daemon
	if err := db.Where("server_id = ?", site.ServerID).Find(&daemons).Error; err != nil {
		return nil, err
	}
	for _, daemon := range daemons {
		directory := ""
		if daemon.Directory != nil {
			directory = *daemon.Directory
		}
		found.add(site, daemon.ID, daemon.Command, directory, false, "daemons")
	}
	return found, nil
}

func (r LaravelResources) add(site *models.Site, id, command, directory string, siteScoped bool, tab string) {
	match := artisanCommand.FindStringSubmatchIndex(command)
	if match == nil {
		return
	}
	script, verb := command[match[2]:match[3]], command[match[4]:match[5]]
	var feature sitetypes.LaravelFeature
	switch verb {
	case "schedule:run", "schedule:work":
		feature = sitetypes.LaravelFeatureScheduler
	case "queue:work", "queue:listen":
		feature = sitetypes.LaravelFeatureQueue
	case "horizon":
		feature = sitetypes.LaravelFeatureHorizon
	case "inertia:start-ssr":
		feature = sitetypes.LaravelFeatureInertia
	case "reverb:start":
		feature = sitetypes.LaravelFeatureReverb
	case "octane:start":
		feature = sitetypes.LaravelFeatureOctane
	default:
		return
	}
	if id == support.FeatureResourceID(site.ID, feature.String()) {
		return
	}
	if managed := site.GetEnabledFeature(feature.String()); managed != nil {
		for _, resourceID := range []*string{managed.QueueID, managed.CronID, managed.DaemonID} {
			if resourceID != nil && *resourceID == id {
				return
			}
		}
	}
	if path.IsAbs(script) {
		directory = path.Dir(script)
	} else {
		// A server-level command using a relative artisan path must first
		// select this site's working directory.
		prefix := command[:match[2]]
		for _, cd := range changeDirectory.FindAllStringSubmatch(prefix, -1) {
			for _, candidate := range cd[1:] {
				if candidate != "" {
					directory = candidate
				}
			}
		}
	}
	if directory != "" {
		root := path.Clean(site.Path)
		dir := path.Clean(directory)
		if !path.IsAbs(root) || root == "/" || (dir != root && !strings.HasPrefix(dir, root+"/")) {
			return
		}
	} else if !siteScoped {
		return
	}
	// Prefer the dedicated queue or scheduler screen when both kinds exist.
	if _, present := r[feature.String()]; !present {
		r[feature.String()] = tab
	}
}
