package forge

import "github.com/agent-fox-dev/aflib/issuex"

// NewClientFor builds the issuex client of res as a forge route's call
// does.
func (c *Component) NewClientFor(res Resolution) (issuex.Client, error) { return c.newClient(res) }
