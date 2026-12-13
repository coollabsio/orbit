package sfu

import "time"

const (
	// A probe pads up to its rate for probeFor: twice the estimate (a recheck less), at least probeMinStep more, at
	// most the goal.
	probeFor     = 250 * time.Millisecond
	probeMinStep = 200
	// Its result counts when the device's feedback on it came, within probeResultWithin after it.
	probeResultWithin = 1500 * time.Millisecond
	// After a probe the link carried, the next may start after probeGap.
	probeGap = 500 * time.Millisecond
	// After a probe that found the link's limit, or traffic the link did not deliver, the next (to see whether the
	// link carries more again) waits probeRecheck, and goes up to probeRecheckPercent of the estimate only: twice a
	// full link's rate would overfill its queue every few seconds, and the media would lose packets.
	probeRecheck        = 5 * time.Second
	probeRecheckPercent = 130
	// After a probe that got no feedback, the next waits probeBackoff, twice as long each time, up to
	// probeMaxBackoff.
	probeBackoff    = 2 * time.Second
	probeMaxBackoff = 30 * time.Second
	// Each look measures the traffic of lookFor until lookLag ago (its feedback has come by then): a link that
	// delivers less than goes out carries what arrives.
	lookFor = time.Second
	lookLag = 250 * time.Millisecond
	// Loss (Pion's average) from which the link counts as congested.
	probeLoss = 0.05
	// A probe that went out at probeCloseEnough % of its rate or more, all of it arriving, shows the link carries
	// its rate.
	probeCloseEnough = 85
)

// prober finds out how much more a device's link carries than Pion's estimate says, as str0m's probing did. Pion's
// estimator does not probe and climbs about 8 % a second: after a slow moment, a receiver took 20 s to get its
// layers back (str0m 2 to 8 s). A probe pads up to a higher rate for a moment; the device's feedback says how fast
// it arrived. What arrived (all of it, or the link's limit) is a floor under Pion's estimate, until the link
// delivers less than goes out.
type prober struct {
	floor uint64
	// The probe running or waiting for its feedback (0: none), when it ran (till: the last one), and whether it
	// ended (its padding).
	rate        uint64
	start, till time.Time
	over        bool
	// No probe before next; the wait after the last probe without feedback; limited: the last probe found the
	// link's limit, or the link delivered less than went out (the next probe is a recheck).
	next    time.Time
	backoff time.Duration
	limited bool
}

// step is one look at the link: gcc is Pion's estimate, goal what the wanted layers need (0 or below the estimate:
// nothing more), usage and loss Pion's delay signal and loss; measure the rates of what went out between two times
// (the ackTracker's window).
func (b *prober) step(now time.Time, gcc, goal uint64, usage string, loss float64,
	measure func(from, to time.Time) (send, recv uint64, done bool),
) {
	congested := usage == "overuse" || loss >= probeLoss
	switch {
	case b.rate > 0 && now.Before(b.till):
	case b.rate > 0:
		b.over = true
		send, recv, done := measure(b.start, b.till)
		if !done && now.Before(b.till.Add(probeResultWithin)) {
			return
		}
		b.result(now, send, recv, done)
	default:
		b.watch(now, congested, measure)
		estimate := max(gcc, b.floor)
		if congested || goal <= estimate || now.Before(b.next) {
			return
		}
		rate := estimate * 2
		if b.limited {
			rate = estimate * probeRecheckPercent / 100
		}
		b.rate = min(goal, max(rate, estimate+probeMinStep))
		b.start, b.till = now, now.Add(probeFor)
	}
}

// watch lowers the floor to what the link delivers when that is less than goes out. Pion's delay or loss signal
// alone (a keyframe's burst also makes one) counts only while the feedback is late: a long queue.
func (b *prober) watch(now time.Time, congested bool,
	measure func(from, to time.Time) (send, recv uint64, done bool),
) {
	from, to := now.Add(-lookLag-lookFor), now.Add(-lookLag)
	if from.Before(b.till) {
		// The last probe's traffic, or its queue going down: the probe's result counts.
		return
	}
	send, recv, done := measure(from, to)
	switch {
	case done && recv*10 < send*9:
		b.floor = min(b.floor, recv*95/100)
		b.limited, b.next = true, later(b.next, now.Add(probeRecheck))
	case congested && !done:
		// Pion's estimate (cut to what arrives) leads.
		b.floor = 0
		b.limited, b.next = true, later(b.next, now.Add(probeRecheck))
	}
}

// result takes a probe's rates: what arrived is what the link carries.
func (b *prober) result(now time.Time, send, recv uint64, done bool) {
	rate := b.rate
	b.rate, b.over = 0, false
	switch {
	case !done || send == 0 || recv == 0:
		// No feedback, or too little went out to tell.
		b.backoff = min(max(b.backoff*2, probeBackoff), probeMaxBackoff)
		b.next = now.Add(b.backoff)
	case recv*10 < send*9:
		// The link's limit: what arrived, with a margin.
		b.floor = recv * 95 / 100
		b.backoff, b.next, b.limited = 0, now.Add(probeRecheck), true
	default:
		// All of it arrived. Close to its rate (the cameras send less than their layers' rates, and so will they
		// after a step up): the link carries the rate.
		carried := min(send, recv)
		if carried*100 >= rate*probeCloseEnough {
			carried = rate
		}
		b.floor = max(b.floor, carried)
		b.backoff, b.next, b.limited = 0, now.Add(probeGap), false
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// estimate is the estimate the layers go by.
func (b *prober) estimate(gcc uint64) uint64 { return max(gcc, b.floor) }

// ceiling is what padding fills the link up to: the probe's rate while one runs, else the estimate.
func (b *prober) ceiling(gcc uint64) uint64 {
	if b.rate > 0 && !b.over {
		return max(b.rate, b.estimate(gcc))
	}
	return b.estimate(gcc)
}
