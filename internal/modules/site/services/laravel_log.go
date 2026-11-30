package services

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/kkz6/launch-go/internal/pkg/repository"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

//go:embed laravel_log.php
var laravelLogScript string

var (
	laravelLogFilename = regexp.MustCompile(`^laravel(?:-[0-9]{4}-[0-9]{2}-[0-9]{2})?\.log$`)
	laravelLogCursor   = regexp.MustCompile(`^[1-9][0-9]{0,17}:[0-9a-f]{64}$`)
	laravelLogRevision = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type LaravelLogEntry struct {
	Offset    int64  `json:"offset"`
	Raw       string `json:"raw"`
	Truncated bool   `json:"truncated,omitempty"`
}

type LaravelLogPage struct {
	Files      []string          `json:"files"`
	File       string            `json:"file"`
	Entries    []LaravelLogEntry `json:"entries"`
	NextCursor string            `json:"next_cursor,omitempty"`
	Revision   string            `json:"revision,omitempty"`
	Unchanged  bool              `json:"unchanged,omitempty"`
}

func (s *FileService) ReadLaravelLog(ctx context.Context, teamID, serverID, siteID, file, cursor, revision string) (*LaravelLogPage, error) {
	if (file != "" && !laravelLogFilename.MatchString(file)) ||
		(cursor != "" && (file == "" || !laravelLogCursor.MatchString(cursor))) ||
		(revision != "" && (cursor != "" || !laravelLogRevision.MatchString(revision))) {
		return nil, fiberutil.BadRequest()
	}
	result, err := s.runLaravelLogCommand(ctx, teamID, serverID, siteID, "read", file, cursor, revision)
	if err != nil {
		return nil, err
	}
	page, err := decodeLaravelLogPage([]byte(result))
	if err != nil {
		s.LogError(err, "Failed to decode Laravel log page", "site_id", siteID)
		return nil, fiberutil.Internal()
	}
	return page, nil
}

func decodeLaravelLogPage(data []byte) (*LaravelLogPage, error) {
	var page LaravelLogPage
	if err := json.Unmarshal(data, &page); err != nil {
		return nil, err
	}
	for i := range page.Entries {
		raw, err := base64.StdEncoding.DecodeString(page.Entries[i].Raw)
		if err != nil {
			return nil, err
		}
		page.Entries[i].Raw = string(raw)
	}
	return &page, nil
}

func (s *FileService) ClearLaravelLog(ctx context.Context, teamID, userID, serverID, siteID, file string) error {
	if !laravelLogFilename.MatchString(file) {
		return fiberutil.BadRequest()
	}
	if _, err := s.runLaravelLogCommand(ctx, teamID, serverID, siteID, "clear", file, "", ""); err != nil {
		return err
	}
	s.LogInfo("Laravel log cleared", "team_id", teamID, "user_id", userID, "server_id", serverID, "site_id", siteID, "file", file)
	return nil
}

func (s *FileService) runLaravelLogCommand(ctx context.Context, teamID, serverID, siteID, action, file, cursor, revision string) (string, error) {
	site, err := s.Repos().Site().FindByIDAndServerAndTeam(ctx, siteID, serverID, teamID)
	if repository.IsNotFound(err) || (site != nil && !site.Type.IsLaravel()) {
		return "", fiberutil.NotFound()
	}
	if err != nil {
		return "", err
	}
	if s.serverReader == nil || site.User == "" {
		return "", fiberutil.Internal()
	}
	server, err := s.serverReader.FindServerByID(ctx, serverID)
	if err != nil {
		return "", err
	}
	if server.TeamID != teamID {
		return "", fiberutil.NotFound()
	}
	client, err := taskrunner.NewSSHClientFromConnection(server.ConnectionAsUser(site.User))
	if err != nil {
		s.LogError(err, "Failed to configure Laravel log connection", "site_id", siteID)
		return "", fiberutil.Internal()
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := client.ConnectContext(ctx); err != nil {
		s.LogError(err, "Failed to connect for Laravel logs", "site_id", siteID)
		return "", fiberutil.Internal()
	}
	command := buildLaravelLogCommand(site.GetPhpBinary(), site.GetApplicationDirectory()+"/storage/logs", action, file, cursor, revision)
	result, err := client.Run(ctx, command)
	if err != nil {
		s.LogError(err, "Failed to run Laravel log command", "site_id", siteID)
		return "", fiberutil.Internal()
	}
	switch result.ExitCode {
	case 0:
		return result.Stdout, nil
	case 44:
		return "", fiberutil.NotFound()
	case 49:
		return "", fiberutil.Conflict("The log file changed. Refresh to load it again.")
	default:
		s.LogError(fmt.Errorf("exit status %d", result.ExitCode), "Laravel log command failed", "site_id", siteID)
		return "", fiberutil.Internal()
	}
}

func buildLaravelLogCommand(php, directory, action, file, cursor, revision string) string {
	quote := taskrunner.ShellQuote
	script := strings.TrimPrefix(laravelLogScript, "<?php\n")
	return fmt.Sprintf("%s -r %s -- %s %s %s %s %s", quote(php), quote(script), quote(action), quote(directory), quote(file), quote(cursor), quote(revision))
}
