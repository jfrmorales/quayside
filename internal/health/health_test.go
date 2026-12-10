package health

import (
	"strings"
	"testing"
	"time"
)

var (
	t0  = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	opt = Options{Timeout: 3 * time.Minute, StableAfter: 20 * time.Second, MaxRestarts: 2}
)

func running(name, health string, startedAgo time.Duration) Container {
	return Container{Name: name, State: "running", Health: health, StartedAt: t0.Add(-startedAgo)}
}

func TestEvaluate(t *testing.T) {
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	tests := []struct {
		name     string
		cs       []Container
		base     Baseline
		now      time.Time
		want     Decision
		timedOut bool
		statuses []Status
		reasons  []string // substrings, "" to skip
	}{
		{name: "no containers", now: at(time.Second), want: Failed},
		{
			name: "healthy", cs: []Container{running("a", "healthy", time.Hour)},
			now: at(time.Second), want: Pass, statuses: []Status{OK},
		},
		{
			name: "exited 0 is ok", cs: []Container{{Name: "job", State: "exited"}},
			now: at(time.Second), want: Pass, statuses: []Status{OK}, reasons: []string{"one-shot"},
		},
		{
			name: "no healthcheck, stable long ago",
			cs:   []Container{running("a", "", time.Hour)}, now: at(time.Second), want: Pass, statuses: []Status{OK},
		},
		{
			name: "no healthcheck, exactly stable_after",
			cs:   []Container{running("a", "", 20*time.Second)}, now: at(0), want: Pass, statuses: []Status{OK},
		},
		{
			name: "no healthcheck, not yet stable",
			cs:   []Container{running("a", "", 5*time.Second)}, now: at(time.Second), want: Pending, statuses: []Status{Wait},
		},
		{
			name: "no healthcheck, becomes stable later in the wait",
			cs:   []Container{running("a", "", 5*time.Second)}, now: at(16 * time.Second), want: Pass, statuses: []Status{OK},
		},
		{
			name: "no healthcheck, zero StartedAt measured from gate start",
			cs:   []Container{{Name: "a", State: "running"}}, now: at(10 * time.Second), want: Pending, statuses: []Status{Wait},
		},
		{
			name: "no healthcheck, zero StartedAt, stable after gate start",
			cs:   []Container{{Name: "a", State: "running"}}, now: at(25 * time.Second), want: Pass, statuses: []Status{OK},
		},
		{
			name: "starting waits",
			cs:   []Container{running("a", "starting", time.Second)}, now: at(10 * time.Second), want: Pending, statuses: []Status{Wait},
		},
		{
			name: "starting at timeout is a warning",
			cs:   []Container{running("a", "starting", time.Minute), running("b", "healthy", time.Hour)},
			now:  at(3 * time.Minute), want: PassWithWarning, timedOut: true, statuses: []Status{Wait, OK},
		},
		{
			name: "starting plus unhealthy at timeout fails",
			cs:   []Container{running("a", "starting", time.Minute), running("b", "unhealthy", time.Hour)},
			now:  at(3 * time.Minute), want: Failed, timedOut: true, statuses: []Status{Wait, Fail},
		},
		{
			name: "starting before timeout with unhealthy waits",
			cs:   []Container{running("a", "starting", time.Minute), running("b", "unhealthy", time.Hour)},
			now:  at(time.Minute), want: Pending, statuses: []Status{Wait, Fail},
		},
		{
			name: "unhealthy before timeout may recover",
			cs:   []Container{running("a", "unhealthy", time.Hour)}, now: at(time.Minute), want: Pending, statuses: []Status{Fail},
		},
		{
			name: "unhealthy at timeout",
			cs:   []Container{running("a", "unhealthy", time.Hour)}, now: at(3 * time.Minute), want: Failed, timedOut: true, statuses: []Status{Fail},
		},
		{
			name: "restarting before timeout",
			cs:   []Container{{Name: "a", State: "restarting"}}, now: at(time.Minute), want: Pending, statuses: []Status{Fail}, reasons: []string{"restarting"},
		},
		{
			name: "restarting at timeout",
			cs:   []Container{{Name: "a", State: "restarting"}}, now: at(4 * time.Minute), want: Failed, timedOut: true, statuses: []Status{Fail},
		},
		{
			name: "exited non-zero before timeout",
			cs:   []Container{{Name: "a", State: "exited", ExitCode: 1}}, now: at(time.Minute), want: Pending, statuses: []Status{Fail}, reasons: []string{"code 1"},
		},
		{
			name: "exited non-zero at timeout",
			cs:   []Container{{Name: "a", State: "exited", ExitCode: 137}}, now: at(3 * time.Minute), want: Failed, timedOut: true, statuses: []Status{Fail},
		},
		{
			name: "created before timeout",
			cs:   []Container{{Name: "a", State: "created"}}, now: at(time.Second), want: Pending, statuses: []Status{Fail},
		},
		{
			name: "created at timeout",
			cs:   []Container{{Name: "a", State: "created"}}, now: at(3 * time.Minute), want: Failed, timedOut: true, statuses: []Status{Fail},
		},
		{
			name: "unknown state is not ok",
			cs:   []Container{{Name: "a", State: "paused"}}, now: at(3 * time.Minute), want: Failed, timedOut: true, statuses: []Status{Fail},
		},
		{
			name: "restarts reach max: fail now",
			cs:   []Container{{Name: "a", State: "running", Health: "starting", RestartCount: 2}}, base: Baseline{"a": 0},
			now: at(5 * time.Second), want: Failed, statuses: []Status{Fail}, reasons: []string{"restarted 2 times"},
		},
		{
			// Documented behaviour: restarts >= max_restarts fail even when
			// the container later exited 0.
			name: "restarts reach max then exit 0: still fail",
			cs:   []Container{{Name: "a", State: "exited", ExitCode: 0, RestartCount: 2}}, base: Baseline{"a": 0},
			now: at(time.Minute), want: Failed, statuses: []Status{Fail}, reasons: []string{"restarted 2 times"},
		},
		{
			name: "restarts counted from baseline",
			cs:   []Container{{Name: "a", State: "running", Health: "healthy", RestartCount: 6}}, base: Baseline{"a": 5},
			now: at(5 * time.Second), want: Pass, statuses: []Status{OK},
		},
		{
			name: "restarts from baseline reach max",
			cs:   []Container{{Name: "a", State: "running", Health: "healthy", RestartCount: 7}}, base: Baseline{"a": 5},
			now: at(5 * time.Second), want: Failed, statuses: []Status{Fail},
		},
		{
			name: "one below max is not immediate",
			cs:   []Container{{Name: "a", State: "restarting", RestartCount: 1}}, base: Baseline{"a": 0},
			now: at(5 * time.Second), want: Pending, statuses: []Status{Fail},
		},
		{
			name: "container missing from baseline counts from zero",
			cs:   []Container{{Name: "new", State: "restarting", RestartCount: 2}}, base: Baseline{},
			now: at(5 * time.Second), want: Failed, statuses: []Status{Fail},
		},
		{
			name: "immediate failure wins over healthy peers",
			cs:   []Container{running("ok", "healthy", time.Hour), {Name: "bad", State: "running", Health: "healthy", RestartCount: 3}},
			now:  at(time.Second), want: Failed, statuses: []Status{OK, Fail},
		},
		{
			name: "unstable no-healthcheck container at timeout fails",
			cs:   []Container{{Name: "a", State: "running", StartedAt: t0.Add(3*time.Minute - 5*time.Second)}},
			now:  at(3 * time.Minute), want: Failed, timedOut: true, statuses: []Status{Fail}, reasons: []string{"timeout reached"},
		},
		{
			name: "mixed ok and wait",
			cs:   []Container{running("a", "healthy", time.Hour), running("b", "starting", time.Second)},
			now:  at(time.Second), want: Pending, statuses: []Status{OK, Wait},
		},
		{
			name: "orphan exited non-zero is still a failure",
			cs:   []Container{running("a", "healthy", time.Hour), {Name: "old-orphan", State: "exited", ExitCode: 2}},
			now:  at(4 * time.Minute), want: Failed, timedOut: true, statuses: []Status{OK, Fail},
		},
		{
			name: "recovered before timeout",
			cs:   []Container{running("a", "healthy", time.Second)}, now: at(2 * time.Minute), want: Pass, statuses: []Status{OK},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := Evaluate(tc.cs, tc.base, t0, tc.now, opt)
			if res.Decision != tc.want {
				t.Errorf("decision = %s, want %s (%+v)", res.Decision, tc.want, res.Containers)
			}
			if res.TimedOut != tc.timedOut {
				t.Errorf("timedOut = %v, want %v", res.TimedOut, tc.timedOut)
			}
			if tc.statuses == nil {
				return
			}
			if len(res.Containers) != len(tc.statuses) {
				t.Fatalf("got %d verdicts, want %d", len(res.Containers), len(tc.statuses))
			}
			for i, s := range tc.statuses {
				if res.Containers[i].Status != s {
					t.Errorf("verdict[%d] %s = %s (%s), want %s", i, res.Containers[i].Name, res.Containers[i].Status, res.Containers[i].Reason, s)
				}
			}
			for i, r := range tc.reasons {
				if r != "" && !strings.Contains(res.Containers[i].Reason, r) {
					t.Errorf("verdict[%d] reason %q lacks %q", i, res.Containers[i].Reason, r)
				}
			}
		})
	}
}

func TestNewBaseline(t *testing.T) {
	b := NewBaseline([]Container{{Name: "a", RestartCount: 3}, {Name: "b"}})
	if b["a"] != 3 || b["b"] != 0 || len(b) != 2 {
		t.Errorf("%v", b)
	}
}

// A gate that polls: a crash loop is caught by restarts well before timeout.
func TestPollingSequence(t *testing.T) {
	base := NewBaseline([]Container{{Name: "a", State: "running"}})
	steps := []struct {
		at   time.Duration
		c    Container
		want Decision
	}{
		{5 * time.Second, Container{Name: "a", State: "restarting", RestartCount: 1}, Pending},
		{10 * time.Second, Container{Name: "a", State: "running", RestartCount: 1, StartedAt: t0.Add(9 * time.Second)}, Pending},
		{15 * time.Second, Container{Name: "a", State: "restarting", RestartCount: 2}, Failed},
	}
	for _, s := range steps {
		if got := Evaluate([]Container{s.c}, base, t0, t0.Add(s.at), opt).Decision; got != s.want {
			t.Errorf("at %s: %s, want %s", s.at, got, s.want)
		}
	}
}
