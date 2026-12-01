package forge

import "github.com/agent-fox-dev/aflib/issuex"

// The reduction's mapping contract, for tests that reduce with a mapping of
// their own.
var (
	ErrNoMapping    = errNoMapping
	ErrMissingField = errMissingField
)

// MapGitHub maps a GitHub delivery of the event and action whose payload is
// the JSON object body, as the reduction does.
func MapGitHub(event, action string, body []byte) ([]HookEvent, error) {
	payload, _ := decodeObject(body)
	return mapGitHub(event, action, payload)
}

// MapGitLab maps a GitLab delivery of the event and action whose payload is
// the JSON object body, as the reduction does.
func MapGitLab(event, action string, body []byte) ([]HookEvent, error) {
	payload, _ := decodeObject(body)
	return mapGitLab(event, action, payload)
}

// NewClientFor builds the issuex client of res as a forge route's call
// does.
func (c *Component) NewClientFor(res Resolution) (issuex.Client, error) { return c.newClient(res) }
