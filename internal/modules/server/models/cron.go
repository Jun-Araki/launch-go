package models

import (
	"fmt"

	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
)

// Cron represents a scheduled cron job on a server
type Cron struct {
	basemodels.BaseModel
	basemodels.InstallableModel
	basemodels.ServerScoped
	SiteID        *string                `gorm:"column:site_id;type:char(26);index" json:"site_id,omitempty"`
	User          string                 `gorm:"type:varchar(255);not null" json:"user"`
	Expression    string                 `gorm:"type:varchar(255);not null" json:"expression"`
	Command       dbtype.EncryptedString `gorm:"type:longtext;not null" json:"-"`
	ScriptID      *string                `gorm:"column:script_id;type:char(26);index" json:"script_id,omitempty"`
	ScriptName    string                 `gorm:"type:varchar(255);not null;default:''" json:"script_name"`
	ScriptContent dbtype.EncryptedString `gorm:"type:longtext" json:"-"`
	Frequency     string                 `gorm:"type:varchar(255);not null" json:"frequency"`
	Hidden        bool                   `gorm:"type:tinyint(1);not null;default:0" json:"hidden"`

	// Relations
	Server *Server `gorm:"foreignKey:ServerID;references:ID" json:"server,omitempty"`
}

func (c *Cron) BeforeCreate(tx *gorm.DB) error {
	if err := c.BaseModel.BeforeCreate(tx); err != nil {
		return err
	}

	if c.User == "" {
		c.User = "root"
	}

	return nil
}

func (Cron) TableName() string {
	return "crons"
}

// Path returns the path to the cron file
func (c *Cron) Path() string {
	return fmt.Sprintf("/etc/cron.d/cron-%s", c.ID)
}

// ScriptPath returns the managed script snapshot location. It deliberately does
// not depend on the selected Unix user, so user changes cannot orphan scripts.
func (c *Cron) ScriptPath() string {
	return fmt.Sprintf("/var/lib/launchctl/cron/%s.sh", c.ID)
}

func (c *Cron) Source() string {
	if c.ScriptID != nil {
		return "saved_script"
	}
	if c.ScriptContent.String() != "" {
		return "inline_script"
	}
	return "command"
}

// GetLogPath returns the path to the cron log file
// Requires Server to be preloaded for working_directory
func (c *Cron) GetLogPath() string {
	workingDir := ""
	if c.Server != nil && c.Server.WorkingDirectory != nil {
		workingDir = *c.Server.WorkingDirectory
	}
	return fmt.Sprintf("%s/cron-%s.log", basemodels.GetWorkingDir(c.User, workingDir), c.ID)
}

// GetCommand returns the decrypted command string
func (c *Cron) GetCommand() string {
	return c.Command.String()
}

// GetTeamID returns the team ID for broadcasting (requires Server to be preloaded)
func (c *Cron) GetTeamID() string {
	if c.Server != nil {
		return c.Server.TeamID
	}
	return ""
}

// GetServerID returns the server ID
func (c *Cron) GetServerID() string {
	return c.ServerID
}

// BroadcastName returns the model name for broadcasting
func (c *Cron) BroadcastName() string {
	return "cron"
}

// BroadcastPayload returns the data to broadcast
func (c *Cron) BroadcastPayload() map[string]any {
	return map[string]any{
		"id":        c.ID,
		"server_id": c.ServerID,
	}
}

// GetFrequency derives the frequency name from the cron expression.
// This provides a single source of truth - the expression determines the frequency.
func (c *Cron) GetFrequency() string {
	return types.CronSchedule(c.Expression).FrequencyName()
}
