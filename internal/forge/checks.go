package forge

// CICheck is one CI result on a PR head that the forge reports, other
// than the rebasebot check itself.
type CICheck struct {
	Name string `json:"name"`
	// Status is queued, in_progress or pending until the check finishes,
	// then completed.
	Status string `json:"status"`
	// Conclusion is set once Status is completed: success, failure,
	// error, cancelled, timed_out, action_required, neutral or skipped.
	Conclusion string `json:"conclusion,omitempty"`
	Summary    string `json:"summary,omitempty"`
	URL        string `json:"url,omitempty"`
}

// Completed is the Status of a finished check.
const Completed = "completed"

// ChecksReader is a forge that can read the CI checks on a head.
type ChecksReader interface {
	// Checks lists every check on head except CheckName.
	Checks(head string) ([]CICheck, error)
}
