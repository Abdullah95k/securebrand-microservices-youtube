package proxypool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// imagePool is a pool of n addresses in subnets of their own, with the
// production brake and a clock that the test moves (it also moves by itself
// a little at every look, so that waits end).
func imagePool(t *testing.T, n int, cfg Config) (*Pool, *atomic.Int64) {
	t.Helper()
	var hosts []string
	for i := range n {
		hosts = append(hosts, fmt.Sprintf("10.%d.0.1:80", i))
	}
	cfg.MinInterval, cfg.Jitter = time.Millisecond, noJitter
	cfg.FailoverDelayMin, cfg.FailoverDelayMax = time.Microsecond, 2*time.Microsecond
	p := New(makeProxies(t, hosts...), cfg, 1)
	clock := &atomic.Int64{}
	p.now = func() time.Time { return t0.Add(time.Duration(clock.Add(int64(time.Millisecond)))) }
	return p, clock
}

// ask sends one request of class c that the first `refusals` addresses
// refuse.
func ask(p *Pool, c Class, refusals int) (Result, error) {
	n := 0
	return p.Do(context.Background(), c, func(context.Context, *Proxy) (Outcome, error) {
		if n++; n <= refusals {
			return Blocked, errors.New("HTTP 403")
		}
		return OK, nil
	})
}

func resting(p *Pool, c Class) int {
	n := 0
	for _, px := range p.Stats().Proxies {
		if _, ok := px.CoolUntil[c]; ok {
			n++
		}
	}
	return n
}

// 25 December: five pictures that every address was refused, asked for again
// and again, held the whole pool at 10–15%. They must change nothing for
// anyone: no brake, no rest, no quarantine, and the other pictures go on.
func TestRefusedPicturesSlowNothing(t *testing.T) {
	p, clock := imagePool(t, 40, Config{})
	for day := range 4 {
		for i := range 25 {
			_, err := ask(p, ClassCDN, 99)
			if !errors.Is(err, ErrPictureRefused) || !errors.Is(err, ErrParked) || !strings.Contains(err.Error(), "HTTP 403") {
				t.Fatalf("day %d, picture %d: %v; want ErrPictureRefused with the reason", day, i, err)
			}
			if _, err := ask(p, ClassCDN, 0); err != nil {
				t.Fatalf("day %d: the next picture: %v", day, err)
			}
		}
		clock.Add(int64(24 * time.Hour))
	}
	st := p.Stats()
	if st.Speed != 1 || st.Pauses != 0 || st.SubnetCooldowns != 0 || st.ImageStops != 0 {
		t.Errorf("speed %v, %d pauses, %d subnet rests, %d image stops; want nothing slowed", st.Speed, st.Pauses, st.SubnetCooldowns, st.ImageStops)
	}
	if n := resting(p, ClassCDN); n != 0 {
		t.Errorf("%d addresses rest for pictures that every address was refused", n)
	}
	for _, px := range st.Proxies {
		if px.Quarantined {
			t.Errorf("%s in quarantine for pictures", px.ID)
		}
	}
	if st.PicturesRefused != 100 {
		t.Errorf("pictures refused: %d, want 100", st.PicturesRefused)
	}
}

// An address that refused a picture which another address then got rests, for
// images only: the refusal was the address's. So does one whose request
// ended before the picture was tried enough.
func TestAddressRefusedAPictureRestsForImagesOnly(t *testing.T) {
	p, _ := imagePool(t, 40, Config{})
	res, err := ask(p, ClassCDN, 1)
	if err != nil || len(res.BlockedOn) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	tries := 0
	_, err = p.Do(context.Background(), ClassCDN, func(_ context.Context, px *Proxy) (Outcome, error) {
		if px.ID() == res.BlockedOn[0] {
			t.Error("a resting address was asked for a picture")
		}
		if tries++; tries == 1 {
			return Blocked, errors.New("HTTP 429")
		}
		return Fatal, errors.New("bad request")
	})
	if err == nil {
		t.Fatal("want the fatal error")
	}
	if n := resting(p, ClassCDN); n != 2 {
		t.Errorf("%d addresses rest for images, want 2", n)
	}
	if n := resting(p, ClassNext); n != 0 || p.Stats().Speed != 1 {
		t.Errorf("%d addresses rest for pages, speed %v; an image's refusal is no page's", n, p.Stats().Speed)
	}
}

// Blocks on pages three times a day, three days in a row, quarantine an
// address; refused pictures never do.
func TestRefusedPicturesNeverQuarantine(t *testing.T) {
	for c, want := range map[Class]bool{ClassNext: true, ClassCDN: false} {
		p, _ := imagePool(t, 40, Config{})
		st := p.states[0]
		for day := range 4 {
			for i := range 4 {
				p.releaseAt(t0.Add(time.Duration(24*day+i)*time.Hour), st, c, Blocked)
			}
		}
		if st.quarantined != want {
			t.Errorf("%s: quarantined %v, want %v", c, st.quarantined, want)
		}
	}
}

// Images stop for an hour when three pictures in a row are refused
// everywhere, or when more than a fifth of the addresses rest for images.
// Page requests go on, and images come back by themselves.
func TestImagesStopAfterSeveralRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ requests, refusals int }{
		"pictures in a row":   {3, 99},
		"a fifth of the pool": {5, 2}, // 10 of 40 addresses at the fifth request
	} {
		p, clock := imagePool(t, 40, Config{})
		for i := range tc.requests {
			if p.ImagesStopped() {
				t.Fatalf("%s: stopped after %d requests, want %d", name, i, tc.requests)
			}
			_, _ = ask(p, ClassCDN, tc.refusals)
		}
		if !p.ImagesStopped() || p.Stats().ImagesStoppedUntil.IsZero() || p.Stats().ImageStops != 1 {
			t.Fatalf("%s: images go on", name)
		}
		if _, err := ask(p, ClassCDN, 0); !errors.Is(err, ErrImagesStopped) {
			t.Errorf("%s: a picture while images rest: %v, want ErrImagesStopped at once", name, err)
		}
		if _, err := ask(p, ClassNext, 0); err != nil || p.Stats().Speed != 1 {
			t.Errorf("%s: pages must go on at full speed: %v, speed %v", name, err, p.Stats().Speed)
		}
		clock.Add(int64(time.Hour))
		if _, err := ask(p, ClassCDN, 0); err != nil || p.ImagesStopped() || !p.Stats().ImagesStoppedUntil.IsZero() {
			t.Errorf("%s: images must come back after an hour: %v", name, err)
		}
	}
}

// ImageGap paces images over the whole pool; pages are not held back by it.
func TestImageGapIsPoolWide(t *testing.T) {
	const gap = 40 * time.Millisecond
	p, _ := imagePool(t, 40, Config{ImageGap: gap})
	p.now = time.Now
	start := time.Now()
	for range 6 {
		if _, err := ask(p, ClassCDN, 0); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took < 5*gap {
		t.Errorf("6 pictures in %v, want at least %v", took, 5*gap)
	}
	if st, wait := p.pickAt(time.Now(), ClassCDN, nil, ""); st != nil || wait.IsZero() {
		t.Error("the next picture must wait its turn")
	}
	if st, _ := p.pickAt(time.Now(), ClassNext, nil, ""); st == nil {
		t.Error("a page request must not wait for the images' turn")
	}
}
