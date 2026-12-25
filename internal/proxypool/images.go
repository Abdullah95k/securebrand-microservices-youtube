package proxypool

import (
	"errors"
	"fmt"
	"time"
)

// Images (ClassCDN) have rules of their own (the owner, 25 December 2026):
// they must never slow down videos and comments. That day five commenters'
// pictures, refused by every address that asked, were each tried again
// within minutes on three fresh addresses; the refusals fed the pool brake
// and held every request at 10–15% for over an hour.
//
//   - Their refusals never feed the brake or the quarantine (the defaults of
//     BrakeIgnore and QuarantineIgnore).
//   - A picture that ParkAfter addresses refused is the picture's own
//     trouble: those addresses don't rest. An address that refused a picture
//     which another address then got does rest, for images only.
//   - ImageGap is a pace over the whole pool, on top of each IP's own gap.
//   - They stop for ImageStop when several refusals come close together:
//     ImageStopAfter pictures in a row refused by every address, or more than
//     BrakeSlowFraction of the addresses resting for images within
//     BrakeWindow. Acquire then answers ErrImagesStopped at once.

// ErrImagesStopped: images rest after several refusals; retry them later.
var ErrImagesStopped = errors.New("proxypool: image downloads have stopped for a while after several refusals")

// ErrPictureRefused is ErrParked for an image: ParkAfter addresses refused
// it, so another address won't help.
var ErrPictureRefused = fmt.Errorf("%w (every IP asked refused this picture)", ErrParked)

// inDoubt reports whether a refusal of class c is judged only when the
// request ends (judgeImage). A pool that parks after one address can't tell
// the picture from the address, so there the address rests, as ever.
func (p *Pool) inDoubt(c Class) bool { return c == ClassCDN && p.cfg.ParkAfter > 1 }

// refused returns the proxy to the pool after a refusal in doubt: only its
// gap applies until the request ends.
func (l *Lease) refused() {
	l.once.Do(func() {
		l.pool.mu.Lock()
		defer l.pool.mu.Unlock()
		l.st.inFlight = false
		l.st.nextAllowed = l.pool.now().Add(l.pool.intervalLocked())
	})
}

// judgeImage says whose the refusals of an ended image request were: the
// picture's, when ParkAfter addresses refused it, and otherwise the
// addresses' (another one got it, or the request ended early). Caller holds
// p.mu.
func (p *Pool) judgeImage(now time.Time, res Result, err error) {
	if errors.Is(err, ErrPictureRefused) {
		p.picturesRefused++
		p.refusedInRow++
		if p.refusedInRow >= p.cfg.ImageStopAfter {
			p.stopImages(now)
		}
		return
	}
	if err == nil {
		p.refusedInRow = 0
	}
	for _, id := range res.BlockedOn {
		p.blockLocked(now, p.byID[id], ClassCDN)
		p.imageBlocks = append(p.imageBlocks, blockEvent{at: now, proxy: id})
	}
	if len(res.BlockedOn) > 0 {
		var share float64
		if p.imageBlocks, share = p.blockedShare(now, p.imageBlocks); share > p.cfg.BrakeSlowFraction {
			p.stopImages(now)
		}
	}
}

// stopImages stops image requests for ImageStop. Caller holds p.mu.
func (p *Pool) stopImages(now time.Time) {
	if p.cfg.DisableBrake || now.Before(p.imagesStopped) {
		return
	}
	p.imagesStopped = now.Add(p.cfg.ImageStop)
	p.imageStops++
	p.refusedInRow, p.imageBlocks = 0, nil // counted afresh after the stop
}

// ImagesStopped reports whether image downloads rest now, so that nobody
// takes jobs for them.
func (p *Pool) ImagesStopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.now().Before(p.imagesStopped)
}
