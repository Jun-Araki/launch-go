package dto

import (
	"github.com/kkz6/launch-go/internal/modules/auth/models"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestOrganisationDetailsInvitationVisibility(t *testing.T) {
	team := &models.Team{UserID: "owner", Name: "Studio"}
	invitations := []models.TeamInvitation{{Email: "private@example.com"}}
	for _, role := range []string{"admin", "editor", "member"} {
		t.Run(role, func(t *testing.T) {
			members := []models.TeamMember{{UserID: "viewer", Role: &role}}
			response := ToTeamDetailResponse(team, members, invitations, "viewer")
			require.Equal(t, role == "admin", len(response.Invitations) > 0)
			require.False(t, response.Permissions.CanRemoveTeamMembers)
		})
	}
	owner := ToTeamDetailResponse(team, nil, invitations, "owner")
	require.Len(t, owner.Invitations, 1)
	require.True(t, owner.Permissions.CanRemoveTeamMembers)
}
