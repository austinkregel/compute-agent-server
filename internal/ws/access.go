package ws

import (
	"github.com/austinkregel/compute-agent-server/internal/state"
	"github.com/austinkregel/compute-agent/pkg/deviceauth"
)

// Why a machine can't be sent a command, as people read it.
const (
	Offline          = "client offline"
	refusedPending   = "this machine waits for an administrator to approve it"
	refusedReporting = "this machine only reports: it takes no commands but its own update"
	refusedOther     = "this machine can't be sent this command"
)

// metricEvents is all that a machine may send unless every command may be sent to it. The
// others answer commands, or would show up on the dashboards as if they did.
var metricEvents = map[string]bool{
	"stats":             true,
	"container_metrics": true,
}

// limited says whether a machine may be asked for less than everything.
func limited(a state.Access) bool {
	if a.SharedSecret && a.State == "" {
		return false
	}
	return a.State != deviceauth.StateApproved || a.Scope != deviceauth.ScopeFull
}

// mayReceive says whether a command may be sent to a machine.
func mayReceive(a state.Access, event string) bool {
	switch event {
	case "identity_offer", "identity_accepted":
		return a.SharedSecret
	case "device_state":
		return a.State == deviceauth.StatePending || a.State == deviceauth.StateApproved
	case "agent_update":
		return !limited(a) || a.State == deviceauth.StateApproved && a.Scope == deviceauth.ScopeReporting
	default:
		return !limited(a)
	}
}

// maySend says whether an event from a machine is taken.
func maySend(a state.Access, event string) bool {
	return !limited(a) || metricEvents[event]
}

// refusalOf says why a command can't go over this connection, or "". The caller holds
// entry.Mu.
func refusalOf(entry *state.ClientEntry, event string) string {
	switch {
	case entry.Closed:
		return Offline
	case mayReceive(entry.Access, event):
		return ""
	case entry.Access.State == deviceauth.StatePending:
		return refusedPending
	case entry.Access.State == deviceauth.StateApproved && limited(entry.Access):
		return refusedReporting
	}
	return refusedOther
}

// Refusal says why SendSignedCommand would not send this command to a machine, or "". It is
// for telling people; what counts is what SendSignedCommand does.
func Refusal(store *state.Store, clientID, event string) string {
	entry := store.GetClient(clientID)
	if entry == nil {
		return Offline
	}
	entry.Mu.Lock()
	defer entry.Mu.Unlock()
	return refusalOf(entry, event)
}
