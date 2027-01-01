package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
)

// At least one job per channel: none would stop the channels' work.
func TestChannelJobs(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for args, refused := range map[string]bool{"-channel-jobs=1": false, "-channel-jobs=3": false, "-channel-jobs=0": true, "-channel-jobs=-1": true} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), strings.Fields(args))
		if err == nil {
			t.Fatalf("%s: started without a proxy list", args)
		}
		if got := strings.Contains(err.Error(), "-channel-jobs"); got != refused {
			t.Errorf("%s: %v; refused %v, want %v", args, err, got, refused)
		}
	}
}

// A negative pace for images is refused; 0 lifts it.
func TestImagesPerMinute(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for args, refused := range map[string]bool{"-images-per-minute=60": false, "-images-per-minute=0": false, "-images-per-minute=-1": true} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), strings.Fields(args))
		if err == nil {
			t.Fatalf("%s: started without a proxy list", args)
		}
		if got := strings.Contains(err.Error(), "-images-per-minute"); got != refused {
			t.Errorf("%s: %v; refused %v, want %v", args, err, got, refused)
		}
	}
}

// A negative number of API units is refused; 0 makes no call.
func TestAPIUnitsPerDay(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for args, refused := range map[string]bool{"-api-units-per-day=9500": false, "-api-units-per-day=0": false, "-api-units-per-day=-1": true} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), strings.Fields(args))
		if err == nil {
			t.Fatalf("%s: started without a proxy list", args)
		}
		if got := strings.Contains(err.Error(), "-api-units-per-day"); got != refused {
			t.Errorf("%s: %v; refused %v, want %v", args, err, got, refused)
		}
	}
}

// The daily look at every video: off, compare or on, within its own units.
func TestAPIVideoLooks(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for args, refused := range map[string]bool{"-api-video-looks=off": false, "-api-video-looks=compare": false, "-api-video-looks=on": false, "-api-video-looks=yes": true,
		"-api-video-look-units-per-day=0": false, "-api-video-look-units-per-day=-1": true} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), strings.Fields(args))
		if err == nil {
			t.Fatalf("%s: started without a proxy list", args)
		}
		if got := strings.Contains(err.Error(), "-api-video-look"); got != refused {
			t.Errorf("%s: %v; refused %v, want %v", args, err, got, refused)
		}
	}
}

// Comparing comment counts over the API is on or off, nothing else.
func TestAPICommentCounts(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for args, refused := range map[string]bool{"-api-comment-counts=off": false, "-api-comment-counts=compare": false, "-api-comment-counts=on": true} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), strings.Fields(args))
		if err == nil {
			t.Fatalf("%s: started without a proxy list", args)
		}
		if got := strings.Contains(err.Error(), "-api-comment-counts"); got != refused {
			t.Errorf("%s: %v; refused %v, want %v", args, err, got, refused)
		}
	}
}

// The tiers with lighter comment checks: none by default, and a list with
// anything but tiers stops the worker before it starts.
func TestLightCommentChecksHoldTiers(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for list, want := range map[string]string{"": "map[]", "A": "map[A:true]", " A, b,": "map[A:true B:true]"} {
		if got, err := parseTiers(list); err != nil || fmt.Sprint(got) != want {
			t.Errorf("%q: %v (%v), want %s", list, got, err, want)
		}
	}
	for list, refused := range map[string]bool{"": false, "A,B": false, "A,X": true, "true": true} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), []string{"-light-comment-checks=" + list})
		if err == nil {
			t.Fatalf("%q: started without a proxy list", list)
		}
		if got := strings.Contains(err.Error(), "-light-comment-checks"); got != refused {
			t.Errorf("%q: %v; refused %v, want %v", list, err, got, refused)
		}
	}
}

// The share for commenters' pictures leaves at least one job for the rest,
// or the worker doesn't start.
func TestAvatarWorkersBelowWorkers(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for args, refused := range map[string]bool{
		"-workers=20 -avatar-workers=3":  false,
		"-workers=1 -avatar-workers=0":   false,
		"-workers=1":                     false,
		"-workers=20 -avatar-workers=20": true,
		"-workers=20 -avatar-workers=-1": true,
	} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), strings.Fields(args))
		if err == nil {
			t.Fatalf("%s: started without a proxy list", args)
		}
		if got := strings.Contains(err.Error(), "-avatar-workers"); got != refused {
			t.Errorf("%s: %v; refused for the share %v, want %v", args, err, got, refused)
		}
	}
}

// With 0 uploads at once no raw answer would be stored; the worker doesn't
// start.
func TestRawUploads(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for args, refused := range map[string]bool{"": false, "-raw-uploads=1": false, "-raw-uploads=16": false, "-raw-uploads=0": true, "-raw-uploads=17": true} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), strings.Fields(args))
		if err == nil {
			t.Fatalf("%q: started without a proxy list", args)
		}
		if got := strings.Contains(err.Error(), "-raw-uploads"); got != refused {
			t.Errorf("%q: %v; refused %v, want %v", args, err, got, refused)
		}
	}
}

// The planner leaves refreshes out only when pages really stand for them:
// not while they are off or only compared.
func TestAnnouncement(t *testing.T) {
	now := time.Now()
	for mode, want := range map[string]bool{"off": false, "compare": false, "on": true} {
		pages, err := collect.ParsePageNumbers(mode)
		if err != nil {
			t.Fatal(err)
		}
		w := announcement(40, 24, 1, 2*time.Second, 45, pages, now)
		if w.PageNumbers != want {
			t.Errorf("%s: announced %v, want %v", mode, w.PageNumbers, want)
		}
		if w.Proxies != 40 || w.IntervalS != 2 || w.BackfillDays != 45 || w.Jobs != 23 || w.PictureJobs != 1 || !w.At.Equal(now) {
			t.Errorf("announced %+v", w)
		}
	}
}

// How often tier A's videos are read for their numbers: never more often
// than the plan says, and not much less often either.
func TestRefreshIntervals(t *testing.T) {
	t.Setenv(EnvProxiesFile, t.TempDir()+"/none")
	for args, refused := range map[string]bool{"": false, "-refresh-new=30m": false, "-refresh-new=1h": false, "-refresh-new=29m": true, "-refresh-new=3h": true,
		"-refresh-month=6h": false, "-refresh-month=24h": false, "-refresh-month=5h": true, "-refresh-month=25h": true} {
		err := workerCmd(context.Background(), nil, slog.New(slog.DiscardHandler), strings.Fields(args))
		if err == nil {
			t.Fatalf("%s: started without a proxy list", args)
		}
		name, _, _ := strings.Cut(args, "=")
		if got := name != "" && strings.Contains(err.Error(), name+" must be"); got != refused {
			t.Errorf("%s: %v; refused %v, want %v", args, err, got, refused)
		}
	}
}
