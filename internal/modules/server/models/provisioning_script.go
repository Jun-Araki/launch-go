package models

// ProvisioningScript is an immutable snapshot of a setup step. It intentionally
// has no foreign key: deleting or editing the library script must not change an
// already requested provision or its retry.
type ProvisioningScript struct {
	StepID   string `json:"step_id"`
	ScriptID string `json:"script_id,omitempty"`
	Name     string `json:"name"`
	RunAs    string `json:"run_as"`
	Content  string `json:"content"`
}
