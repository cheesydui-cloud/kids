package installscript

import _ "embed"

// AgentInstall is the node-only installer served at /v1/install-agent.
//
//go:embed install-agent.sh
var AgentInstall string

// Po0Exit is the exit-machine tinyproxy setup served at /v1/po0-exit.
// The panel asks the operator to run it with bash, never to source it.
//
//go:embed po0-exit.sh
var Po0Exit string
