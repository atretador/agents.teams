// Package agentsteams holds the files `agents-teams install` writes: the harness skills, the pi
// extension and the systemd unit. They are embedded so a binary from `go install` or a release
// can wire up a harness without a checkout.
package agentsteams

import "embed"

//go:embed skills pi-extension/index.ts pi-extension/package.json deploy/agents-teams.service
var Assets embed.FS
