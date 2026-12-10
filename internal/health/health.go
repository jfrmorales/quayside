// Package health implements the health gate as a pure state machine. It knows
// nothing about Docker: the caller polls the containers of a compose project,
// passes a snapshot to Evaluate, and acts on the decision.
package health

import (
	"fmt"
	"time"
)

// Container is a snapshot of one container of the project.
type Container struct {
	Name         string
	State        string    // docker state: running, restarting, exited, created, ...
	Health       string    // "healthy", "unhealthy", "starting" or "" when there is no healthcheck
	ExitCode     int       // meaningful when State is "exited"
	RestartCount int       // docker's cumulative restart count
	StartedAt    time.Time // when the container last started
}

// Options are the health settings of the project.
type Options struct {
	Timeout     time.Duration
	StableAfter time.Duration
	MaxRestarts int
}

// Baseline holds each container's restart count when the gate started, so
// only restarts that happen during the wait are counted.
type Baseline map[string]int

// NewBaseline records the restart counts of a snapshot.
func NewBaseline(cs []Container) Baseline {
	b := make(Baseline, len(cs))
	for _, c := range cs {
		b[c.Name] = c.RestartCount
	}
	return b
}

// Status is the verdict for one container.
type Status string

const (
	OK   Status = "ok"
	Wait Status = "wait"
	Fail Status = "fail"
)

// Verdict is the result for one container.
type Verdict struct {
	Name   string
	Status Status
	Reason string
	// Immediate marks a failure that does not wait for the timeout
	// (max_restarts reached).
	Immediate bool
	// Starting marks a wait caused by a healthcheck still in "starting".
	Starting bool
}

// Decision is the overall outcome of one evaluation.
type Decision string

const (
	// Pass: every container is ok.
	Pass Decision = "pass"
	// Pending: keep polling.
	Pending Decision = "wait"
	// Failed: the deploy failed the gate.
	Failed Decision = "fail"
	// PassWithWarning: the timeout was reached and the only containers that
	// are not ok are still in healthcheck "starting".
	PassWithWarning Decision = "pass-with-warning"
)

// Result is the outcome of one evaluation.
type Result struct {
	Decision   Decision
	TimedOut   bool
	Containers []Verdict
	// Reason explains a decision that no single container accounts for.
	Reason string
}

// Evaluate applies the health gate rules to a snapshot.
//
// base is the Baseline taken when the gate started, start is that moment and
// now the time of the snapshot. A container missing from base is treated as
// having started with zero restarts.
func Evaluate(cs []Container, base Baseline, start, now time.Time, opt Options) Result {
	res := Result{TimedOut: now.Sub(start) >= opt.Timeout}
	if len(cs) == 0 {
		// A successful `up` that leaves no container behind is not healthy:
		// nothing was checked, so nothing may be tagged as good.
		res.Decision = Failed
		res.Reason = "no containers found for the project"
		return res
	}
	res.Containers = make([]Verdict, 0, len(cs))

	var anyFail, anyImmediate, anyWait, onlyStartingWaits = false, false, false, true
	for _, c := range cs {
		v := evalContainer(c, base, start, now, opt)
		if res.TimedOut && v.Status == Wait && !v.Starting {
			// A container that never had time to prove it is stable cannot
			// be confirmed as up; only "starting" is tolerated.
			v.Status = Fail
			v.Reason += " (timeout reached)"
		}
		switch v.Status {
		case Fail:
			anyFail = true
			anyImmediate = anyImmediate || v.Immediate
		case Wait:
			anyWait = true
			onlyStartingWaits = onlyStartingWaits && v.Starting
		}
		res.Containers = append(res.Containers, v)
	}

	switch {
	case anyImmediate:
		res.Decision = Failed
	case res.TimedOut && anyFail:
		res.Decision = Failed
	case res.TimedOut && anyWait && onlyStartingWaits:
		res.Decision = PassWithWarning
	case anyFail || anyWait:
		res.Decision = Pending
	default:
		res.Decision = Pass
	}
	return res
}

func evalContainer(c Container, base Baseline, start, now time.Time, opt Options) Verdict {
	v := Verdict{Name: c.Name}

	if opt.MaxRestarts > 0 {
		if n := c.RestartCount - base[c.Name]; n >= opt.MaxRestarts {
			v.Status = Fail
			v.Immediate = true
			v.Reason = fmt.Sprintf("restarted %d times during the wait (max_restarts %d)", n, opt.MaxRestarts)
			return v
		}
	}

	switch c.State {
	case "exited":
		if c.ExitCode == 0 {
			return ok(v, "exited 0 (one-shot task)")
		}
		return fail(v, fmt.Sprintf("exited with code %d", c.ExitCode))
	case "restarting":
		return fail(v, "restarting")
	case "created":
		return fail(v, "created but never started")
	case "running":
		switch c.Health {
		case "healthy":
			return ok(v, "healthy")
		case "unhealthy":
			return fail(v, "unhealthy")
		case "starting":
			v.Status = Wait
			v.Starting = true
			v.Reason = "healthcheck starting"
			return v
		case "":
			since := c.StartedAt
			if since.IsZero() {
				since = start
			}
			if up := now.Sub(since); up >= opt.StableAfter {
				return ok(v, fmt.Sprintf("running %s with no healthcheck", up.Truncate(time.Second)))
			}
			v.Status = Wait
			v.Reason = fmt.Sprintf("running with no healthcheck for less than %s", opt.StableAfter)
			return v
		default:
			return fail(v, fmt.Sprintf("unknown health status %q", c.Health))
		}
	default:
		return fail(v, fmt.Sprintf("state %q", c.State))
	}
}

func ok(v Verdict, reason string) Verdict {
	v.Status, v.Reason = OK, reason
	return v
}

func fail(v Verdict, reason string) Verdict {
	v.Status, v.Reason = Fail, reason
	return v
}
