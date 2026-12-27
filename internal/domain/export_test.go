package domain

import "time"

// Dashboard is the dashboard issue's body ([dashboard] issue) as a reconcile
// of the state and the snapshot would post it, for the tests of what it
// shows: the queue itself only renders it within a reconcile
// (Reconciliation.writeDashboard), which also decides whether to write it.
func Dashboard(settings Settings, state *State, snapshot *Snapshot, ordering Ordering, now time.Time) string {
	r := &Reconciliation{settings: settings, snapshot: snapshot, state: state, ordering: ordering}
	return r.renderDashboard(now, Analyze(state, now, AnalyticsWindow), renderFull)
}
