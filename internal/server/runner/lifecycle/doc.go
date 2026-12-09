// Package lifecycle implements a server.Runner that periodically checks agent liveness.
//
// Transitions agents through status stages: (active → inactive → disconnected → deleted)
// Thresholds are expressed as multiples of Config.DefaultHeartbeat;
// deletion waits for the larger of that and Config.DeleteAfter.
// Silence counts from the later of the agent's last poll and the start of this replica's leadership term,
// so neither a control plane that was down nor a replica that did not lead holds that time against its agents.
// A status only ever gets worse here: a poll is what makes an agent active again.
package lifecycle
