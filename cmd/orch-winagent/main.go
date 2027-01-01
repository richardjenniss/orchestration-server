//go:build windows

// orch-winagent is the agent for PCs that run Windows. The server hands it
// out as orch-agent.exe.
package main

import "github.com/richardjenniss/orchestration-server/internal/winagent"

func main() { winagent.Main() }
