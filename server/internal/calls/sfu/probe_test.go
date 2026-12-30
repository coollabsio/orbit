package sfu

import (
	"testing"
	"time"
)

// link is a device's link in the prober's tests: it carries capacity kb/s, the media send at media kb/s (besides
// the probes), and its feedback comes after delay.
type link struct {
	capacity uint64
	media    uint64
	delay    time.Duration
	now      *time.Time
	b        *prober
	// The rate of each probe, as it went out.
	probes []uint64
}

func (l *link) measure(_, to time.Time) (send, recv uint64, done bool) {
	if l.now.Before(to.Add(l.delay)) {
		return 0, 0, false
	}
	// The prober measures a probe's window while it waits for its result, else the last second's media.
	sent := l.media
	if l.b.rate > 0 {
		sent = l.b.rate
	}
	return sent, min(sent, l.capacity), true
}

// run steps the prober every 100 ms for d, with Pion's estimate gcc, the goal and Pion's signal.
func (l *link) run(d time.Duration, gcc, goal uint64, usage string) {
	for end := l.now.Add(d); l.now.Before(end); *l.now = l.now.Add(100 * time.Millisecond) {
		before := l.b.rate
		l.b.step(*l.now, gcc, goal, usage, 0, l.measure)
		if l.b.rate != 0 && before == 0 {
			l.probes = append(l.probes, l.b.rate)
		}
	}
}

func newLink(capacity uint64) *link {
	now := time.Now()
	return &link{capacity: capacity, delay: 200 * time.Millisecond, now: &now, b: &prober{}}
}

func TestProbesThatTheLinkCarriesRaiseTheEstimateUpToTheGoal(t *testing.T) {
	l := newLink(10_000)
	l.run(100*time.Millisecond, 500, 3000, "normal")
	if got := l.b.ceiling(500); got != 1000 {
		t.Fatalf("first probe at %d kb/s", got)
	}
	if got := l.b.estimate(500); got != 500 {
		t.Fatalf("the estimate moved before the probe's feedback: %d", got)
	}
	// While its feedback comes, the probe pads no more.
	l.run(300*time.Millisecond, 500, 3000, "normal")
	if got := l.b.ceiling(500); l.b.rate == 0 || got != 500 {
		t.Fatalf("waiting for the feedback: ceiling %d, probe %d", got, l.b.rate)
	}
	l.run(5*time.Second, 500, 3000, "normal")
	if got := l.b.estimate(500); got != 3000 {
		t.Fatalf("after five seconds: %d (probes %v)", got, l.probes)
	}
	if got := l.b.ceiling(500); got != 3000 {
		t.Fatalf("a probe past the goal: %d", got)
	}
	// Pion's own estimate above the probes counts.
	if got := l.b.estimate(4000); got != 4000 {
		t.Fatalf("Pion's estimate: %d", got)
	}
}

func TestAProbeFasterThanTheLinkFindsWhatTheLinkCarries(t *testing.T) {
	l := newLink(3000)
	l.run(10*time.Second, 500, 8000, "normal")
	// 95 % of what arrived, and no new probe for a while.
	if got := l.b.estimate(500); got != 2850 {
		t.Fatalf("estimate %d (probes %v)", got, l.probes)
	}
	probes := len(l.probes)
	l.run(time.Second, 500, 8000, "normal")
	if len(l.probes) != probes {
		t.Fatalf("probed again at once: %v", l.probes)
	}
	// The link carries more again: a probe a few seconds later finds it.
	l.capacity = 10_000
	l.run(8*time.Second, 500, 8000, "normal")
	if got := l.b.estimate(500); got != 8000 {
		t.Fatalf("after the link came back: %d (probes %v)", got, l.probes)
	}
}

func TestAProbeThatSentABitLessThanItsRateCountsWhenTheLinkCarriedIt(t *testing.T) {
	// The cameras send less than their layers' rates, so a probe goes out at 90 % of its rate; all of it arrives.
	l := newLink(10_000)
	short := func(from, to time.Time) (uint64, uint64, bool) {
		send, _, done := l.measure(from, to)
		return send * 9 / 10, send * 9 / 10, done
	}
	for end := l.now.Add(5 * time.Second); l.now.Before(end); *l.now = l.now.Add(100 * time.Millisecond) {
		l.b.step(*l.now, 500, 3000, "normal", 0, short)
	}
	if got := l.b.estimate(500); got != 3000 {
		t.Fatalf("estimate %d", got)
	}
}

func TestAProbeWithoutFeedbackChangesNothingAndTheNextWaitsLonger(t *testing.T) {
	l := newLink(10_000)
	l.delay = time.Hour
	l.run(20*time.Second, 500, 8000, "normal")
	if got := l.b.estimate(500); got != 500 {
		t.Fatalf("estimate %d", got)
	}
	// Each wait twice the one before: probes at about 0, 4, 9.5, 18 s (1.5 s for the feedback, then 2, 4, 8 s).
	if len(l.probes) > 4 {
		t.Fatalf("%d probes in 20 s", len(l.probes))
	}
}

func TestARecheckAfterAProbeThatFoundTheLinksLimitGoesALittleHigherOnly(t *testing.T) {
	// Twice a full link's rate would overfill its queue every few seconds, and the media would lose packets.
	l := newLink(3000)
	l.run(10*time.Second, 500, 8000, "normal")
	probes := len(l.probes)
	l.run(6*time.Second, 500, 8000, "normal")
	if len(l.probes) != probes+1 || l.probes[probes] != 2850*130/100 {
		t.Fatalf("probes %v", l.probes)
	}
}

func TestALinkThatDeliversLessThanGoesOutLowersTheEstimateToWhatArrives(t *testing.T) {
	l := newLink(10_000)
	l.run(5*time.Second, 500, 3000, "normal")
	if l.b.estimate(500) != 3000 {
		t.Fatalf("probed: %d", l.b.estimate(500))
	}
	// The link carries 600 kb/s now; the cameras still send 2000 kb/s. The probes' floor would hold the estimate
	// above the link.
	l.capacity, l.media = 600, 2000
	l.run(2*time.Second, 500, 3000, "overuse")
	if got := l.b.estimate(500); got != 570 {
		t.Fatalf("after the link slowed down: %d", got)
	}
	// No probe at once on a link that just lost packets.
	probes := len(l.probes)
	l.run(2*time.Second, 500, 3000, "normal")
	if len(l.probes) != probes {
		t.Fatalf("probed: %v", l.probes)
	}
}

func TestACongestionSignalOnALinkThatDeliversEverythingKeepsTheEstimate(t *testing.T) {
	// A keyframe's burst makes Pion see a moment of overuse; all of it arrives.
	l := newLink(10_000)
	l.run(5*time.Second, 500, 3000, "normal")
	l.media = 2000
	l.run(2*time.Second, 500, 3000, "normal")
	l.run(300*time.Millisecond, 500, 3000, "overuse")
	if got := l.b.estimate(500); got != 3000 {
		t.Fatalf("after a moment of overuse: %d", got)
	}
}

func TestCongestionWithLateFeedbackLeavesTheEstimateToPion(t *testing.T) {
	// A long queue: the feedback on the last second has not come. Pion cuts its estimate to what arrives.
	l := newLink(10_000)
	l.run(5*time.Second, 500, 2000, "normal")
	if l.b.estimate(500) != 2000 {
		t.Fatalf("probed: %d", l.b.estimate(500))
	}
	l.delay = 3 * time.Second
	l.run(100*time.Millisecond, 600, 2000, "overuse")
	if got := l.b.estimate(600); got != 600 {
		t.Fatalf("after congestion: %d", got)
	}
	// Congestion right after a probe is the probe's own queue going down: the probe's result stays.
	c := newLink(10_000)
	c.run(time.Second, 500, 1000, "normal")
	c.delay = 3 * time.Second
	c.run(300*time.Millisecond, 500, 1000, "overuse")
	if got := c.b.estimate(500); got != 1000 {
		t.Fatalf("right after the probe: %d", got)
	}
	// No probe while the link is congested, nor when nothing more is wanted.
	d := newLink(10_000)
	d.run(3*time.Second, 500, 2000, "overuse")
	d.run(3*time.Second, 500, 400, "normal")
	if len(d.probes) != 0 {
		t.Fatalf("probed: %v", d.probes)
	}
}
