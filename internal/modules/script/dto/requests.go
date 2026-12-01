package dto

import (
	"encoding/json"

	scripttypes "github.com/kkz6/launch-go/internal/modules/script/types"
)

// CreateScriptRequest represents a request to create a script
type CreateScriptRequest struct {
	Name    string                `json:"name" validate:"required,max=255"`
	RunAs   scripttypes.RunAsUser `json:"run_as" validate:"required,oneof=root local"`
	Content string                `json:"content" validate:"required"`
	TeamID  *string               `json:"team_id,omitempty"`
}

// UpdateScriptRequest represents a request to update a script
type UpdateScriptRequest struct {
	TeamIDSet bool                   `json:"-"`
	Name      *string                `json:"name,omitempty" validate:"omitempty,max=255"`
	RunAs     *scripttypes.RunAsUser `json:"run_as,omitempty" validate:"omitempty,oneof=root local"`
	Content   *string                `json:"content,omitempty"`
	TeamID    *string                `json:"team_id,omitempty"`
}

// ExecutionListOptions controls which runs and fields are needed by an observer.
type ExecutionListOptions struct {
	BatchID  string
	ServerID string
	Summary  bool
}

// ExecuteScriptRequest represents a request to execute a script
type ExecuteScriptRequest struct {
	ServerIDs []string               `json:"server_ids" validate:"required,min=1"`
	RunAs     *scripttypes.RunAsUser `json:"run_as,omitempty" validate:"omitempty,oneof=root local"`
}

// Distinguish omitted team_id (leave sharing unchanged) from null (make personal).
func (r *UpdateScriptRequest) UnmarshalJSON(data []byte) error {
	type request UpdateScriptRequest
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	var decoded request
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*r = UpdateScriptRequest(decoded)
	_, r.TeamIDSet = fields["team_id"]
	return nil
}
