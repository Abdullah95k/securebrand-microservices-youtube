package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"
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
