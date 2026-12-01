package services

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"github.com/hibiken/asynq"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/jobs"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/apperror"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

// ListFirewallRules returns all firewall rules for a server. Signature
// matches IndexNestedFunc.
func (s *Service) ListFirewallRules(ctx context.Context, serverID, teamID string) ([]dto.FirewallRuleResponse, error) {
	if _, err := s.repos.Server().FindByIDAndTeam(ctx, serverID, teamID); err != nil {
		return nil, err
	}
	rules, err := s.repos.FirewallRule().FindByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	out := make([]dto.FirewallRuleResponse, len(rules))
	for i := range rules {
		out[i] = dto.ToFirewallRuleResponse(&rules[i])
	}
	return out, nil
}

// CreateFirewallRule creates a new firewall rule. Signature matches CreateNestedFunc.
func (s *Service) CreateFirewallRule(ctx context.Context, serverID, teamID, userID string, req *dto.CreateFirewallRuleRequest) (dto.FirewallRuleResponse, error) {
	_ = userID
	server, err := s.repos.Server().FindByIDAndTeam(ctx, serverID, teamID)
	if err != nil {
		return dto.FirewallRuleResponse{}, err
	}

	action, err := types.ParseRuleAction(req.Action)
	if err != nil {
		return dto.FirewallRuleResponse{}, err
	}

	rule := &models.FirewallRule{
		Name:     req.Name,
		Action:   action,
		Port:     req.Port,
		FromIPv4: req.FromIPv4,
		Mask:     req.Mask,
		Note:     req.Note,
	}
	rule.ServerID = serverID

	if err := s.checkManagedSSHSource(ctx, server, rule); err != nil {
		return dto.FirewallRuleResponse{}, err
	}

	if err := s.repos.FirewallRule().Create(ctx, rule); err != nil {
		return dto.FirewallRuleResponse{}, err
	}

	s.LogSystemActivity(ctx, rule, "created", "Firewall rule was created")

	if err := s.dispatchFirewallRuleInstallJob(server, rule); err != nil {
		s.LogError(err, "Failed to dispatch firewall rule install job", "server_id", serverID, "rule_id", rule.ID)
	}
	return dto.ToFirewallRuleResponse(rule), nil
}

// Deny/reject rules are inserted first in UFW, so they must not shadow a
// management source. Equivalent customer-owned allow rules could later remove
// the managed UFW rule when the customer deletes their duplicate.
func (s *Service) checkManagedSSHSource(ctx context.Context, server *models.Server, rule *models.FirewallRule) error {
	stored, err := s.repos.FirewallRule().FindByServer(ctx, server.ID)
	if err != nil {
		return err
	}
	for _, existing := range stored {
		if !existing.IsManaged || existing.FromIPv4 == nil {
			continue
		}
		port, _ := strconv.Atoi(existing.Port)
		covers, exact, err := coversSSHPort(rule.Port, port)
		if err != nil {
			return err
		}
		if !covers {
			continue
		}
		var source netip.Prefix
		if rule.FromIPv4 != nil && *rule.FromIPv4 != "" {
			source, err = netip.ParsePrefix(*rule.FromIPv4)
			if err != nil {
				ip, err := netip.ParseAddr(*rule.FromIPv4)
				if err != nil {
					return fiberutil.Validation("Enter a source IP address or CIDR range")
				}
				source = netip.PrefixFrom(ip, ip.BitLen())
			}
			source = source.Masked()
		}
		managed, err := netip.ParsePrefix(*existing.FromIPv4)
		if err != nil {
			return err
		}
		if rule.Action == types.RuleActionAllow {
			if exact && source == managed {
				return fiberutil.Conflict("Launchctl already manages SSH access from this source")
			}
		} else if !source.IsValid() || source.Overlaps(managed) {
			return fiberutil.Conflict("This rule would block Launchctl management SSH access")
		}
	}
	return nil
}

func coversSSHPort(spec string, sshPort int) (covers, exact bool, err error) {
	spec, protocol, _ := strings.Cut(spec, "/")
	if protocol == "udp" {
		return false, false, nil
	}
	if spec == "any" {
		return true, false, nil
	}
	ports := strings.Split(spec, ",")
	for _, item := range ports {
		first, last, isRange := strings.Cut(item, ":")
		if !isRange {
			if port, err := net.LookupPort("tcp", item); err == nil {
				if port == sshPort {
					return true, len(ports) == 1, nil
				}
				continue
			}
			first, last, isRange = strings.Cut(item, "-")
		}
		minPort, minErr := strconv.Atoi(first)
		maxPort, maxErr := strconv.Atoi(last)
		if !isRange || minErr != nil || maxErr != nil || minPort < 1 || minPort > maxPort || maxPort > 65535 {
			return false, false, fiberutil.Validation("Enter a valid port or port range")
		}
		if minPort <= sshPort && sshPort <= maxPort {
			return true, len(ports) == 1 && minPort == maxPort, nil
		}
	}
	return false, false, nil
}

// UpdateFirewallRule updates a firewall rule. Signature matches UpdateNestedFunc.
func (s *Service) UpdateFirewallRule(ctx context.Context, ruleID, serverID, teamID, userID string, req *dto.UpdateFirewallRuleRequest) (dto.FirewallRuleResponse, error) {
	_ = userID
	if _, err := s.repos.Server().FindByIDAndTeam(ctx, serverID, teamID); err != nil {
		return dto.FirewallRuleResponse{}, err
	}

	rule, err := s.repos.FirewallRule().FindByIDAndServer(ctx, ruleID, serverID)
	if err != nil {
		return dto.FirewallRuleResponse{}, err
	}

	if rule.IsManaged {
		return dto.FirewallRuleResponse{}, fiberutil.Conflict("Launchctl manages this SSH rule")
	}

	if req.Name != nil {
		rule.Name = *req.Name
	}
	if req.Note != nil {
		rule.Note = req.Note
	}

	if err := s.repos.FirewallRule().Update(ctx, rule); err != nil {
		return dto.FirewallRuleResponse{}, err
	}
	s.LogSystemActivity(ctx, rule, "updated", "Firewall rule was updated")
	return dto.ToFirewallRuleResponse(rule), nil
}

// DeleteFirewallRule deletes a firewall rule. Signature matches DeleteNestedFunc.
func (s *Service) DeleteFirewallRule(ctx context.Context, ruleID, serverID, teamID, userID string) error {
	_ = userID
	server, err := s.repos.Server().FindByIDAndTeam(ctx, serverID, teamID)
	if err != nil {
		return err
	}

	rule, err := s.repos.FirewallRule().FindByIDAndServer(ctx, ruleID, serverID)
	if err != nil {
		return err
	}

	if rule.IsManaged {
		return fiberutil.Conflict("Launchctl manages this SSH rule")
	}

	s.LogSystemActivity(ctx, rule, "deleted", "Firewall rule deletion requested")

	return s.UninstallOrDelete(ctx, rule.IsInstalled(), ruleID,
		s.repos.FirewallRule().MarkAsUninstalling,
		s.repos.FirewallRule().Delete,
		func() error { return s.dispatchFirewallRuleUninstallJob(server, rule) },
	)
}

func (s *Service) dispatchFirewallRuleInstallJob(server *models.Server, rule *models.FirewallRule) error {
	return s.MustDispatch(func() (*asynq.Task, error) {
		return jobs.NewInstallFirewallRuleTask(server.ID, rule.ID, nil)
	})
}

func (s *Service) dispatchFirewallRuleUninstallJob(server *models.Server, rule *models.FirewallRule) error {
	return s.MustDispatch(func() (*asynq.Task, error) {
		return jobs.NewUninstallFirewallRuleTask(server.ID, rule.ID, nil)
	})
}

// Snapshot the sources approved at creation. Retried provisioning uses these same rows.
func defaultFirewallRules(sshPort int) ([]models.FirewallRule, error) {
	if sshPort == 80 || sshPort == 443 {
		return nil, fiberutil.Validation("Choose an SSH port other than the public HTTP and HTTPS ports (80 and 443)")
	}
	sources, err := config.ManagementSSHSources()
	if err != nil {
		return nil, apperror.ErrServiceUnavailable.WithMessage("Server provisioning is unavailable. A Launchctl administrator must configure the management SSH addresses.").Wrap(err)
	}
	rules := make([]models.FirewallRule, 0, len(sources)+2)
	for _, source := range sources {
		rules = append(rules, models.FirewallRule{
			IsManaged: true,
			Name:      "SSH · Launchctl management",
			Port:      strconv.Itoa(sshPort),
			FromIPv4:  strPtr(source),
			Action:    types.RuleActionAllow,
		})
	}
	return append(rules,
		models.FirewallRule{Name: "http", Port: "80", FromIPv4: strPtr("0.0.0.0"), Mask: strPtr("0"), Action: types.RuleActionAllow},
		models.FirewallRule{Name: "https", Port: "443", FromIPv4: strPtr("0.0.0.0"), Mask: strPtr("0"), Action: types.RuleActionAllow},
	), nil
}

func strPtr(s string) *string { return &s }
