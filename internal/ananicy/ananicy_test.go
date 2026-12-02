package ananicy

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/totallynotzahar/unfairD/internal/config"
)

func TestExtractCommNames(t *testing.T) {
	cases := []struct {
		regex string
		want  []string
	}{
		{regex: `^osu!$`, want: []string{"osu!"}},
		{regex: `^sunshine$`, want: []string{"sunshine"}},
		{regex: `^(sing-box|xray)$`, want: []string{"sing-box", "xray"}},
		{regex: `^(moonlight|moonlight-qt)$`, want: []string{"moonlight", "moonlight-qt"}},
		{regex: `^java$`, want: []string{"java"}},
		{regex: `^osu!(\.exe)?$`, want: []string{"osu!", "osu!.exe"}},
		{regex: `^foo.*bar$`, want: nil},
		{regex: ``, want: nil},
		{regex: `[invalid`, want: nil},
	}

	for _, tc := range cases {
		got := ExtractCommNames(tc.regex)
		if !slices.Equal(got, tc.want) {
			t.Errorf("ExtractCommNames(%q) = %v, want %v", tc.regex, got, tc.want)
		}
	}
}

func TestSyncIdempotentPrunesStalePreservesUserFilesAndCleans(t *testing.T) {
	dir := t.TempDir()
	boolTrue := true
	boolFalse := false

	cfg := &config.GlobalConfig{
		ConfigPath: "/etc/unfaird/config.hjson",
		Ananicy:    config.AnanicyConfig{Enabled: &boolTrue, RulesDir: dir},
		Compositor: config.CompositorConfig{Enabled: &boolTrue},
		Profiles: []*config.Profile{
			{
				Name:         "osu",
				SourceFile:   "/etc/unfaird/profiles.d/osu.hjson",
				AnanicyNames: []string{"osu!.exe"},
				Match:        config.MatchSpec{CommRegex: "^osu!$"},
			},
			{
				Name:       "vpn",
				SourceFile: "/etc/unfaird/profiles.d/vpn.hjson",
				Match:      config.MatchSpec{CommRegex: "^(sing-box|xray)$"},
			},
			{
				Name:        "skip-me",
				AnanicySync: &boolFalse,
				Match:       config.MatchSpec{CommRegex: "^custom$"},
			},
		},
	}

	// Plant a hand-written user file without ManagedMarker (MUST NEVER be deleted)
	// and a stale unfairD-managed file (MUST be pruned).
	userFile := filepath.Join(dir, "99-unfaird-custom-manual.rules")
	if err := os.WriteFile(userFile, []byte("# hand-written\n{ \"name\": \"foo\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(dir, "99-unfaird-removed-profile.rules")
	if err := os.WriteFile(staleFile, []byte(ManagedMarker+"\n{ \"name\": \"old\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reloads := 0
	opts := SyncOptions{
		RulesDir: dir,
		ReloadFn: func() error {
			reloads++
			return nil
		},
	}

	// 1. Initial Sync: creates compositor, osu, vpn; prunes removed-profile; keeps userFile; reloads once.
	res, err := Sync(cfg, opts)
	if err != nil {
		t.Fatalf("Sync #1: %v", err)
	}
	wantCreated := []string{"99-unfaird-compositor.rules", "99-unfaird-osu.rules", "99-unfaird-vpn.rules"}
	if !slices.Equal(res.Created, wantCreated) {
		t.Fatalf("Created = %v, want %v", res.Created, wantCreated)
	}
	if !slices.Equal(res.Removed, []string{"99-unfaird-removed-profile.rules"}) {
		t.Fatalf("Removed = %v, want [99-unfaird-removed-profile.rules]", res.Removed)
	}
	if !res.Reloaded || reloads != 1 {
		t.Fatalf("expected 1 reload, got reloaded=%v reloads=%d", res.Reloaded, reloads)
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("hand-written user file was unexpectedly removed: %v", err)
	}

	osuRaw, err := os.ReadFile(filepath.Join(dir, "99-unfaird-osu.rules"))
	if err != nil {
		t.Fatalf("read 99-unfaird-osu.rules: %v", err)
	}
	osuText := string(osuRaw)
	if !strings.Contains(osuText, ManagedMarker) ||
		!strings.Contains(osuText, `{ "name": "osu!" }`) ||
		!strings.Contains(osuText, `{ "name": "osu!.exe" }`) {
		t.Fatalf("unexpected 99-unfaird-osu.rules content:\n%s", osuText)
	}

	// 2. Second Sync with identical config: 0 changes, 0 reloads (strictly idempotent).
	res2, err := Sync(cfg, opts)
	if err != nil {
		t.Fatalf("Sync #2: %v", err)
	}
	if res2.Changed() || res2.Reloaded || reloads != 1 {
		t.Fatalf("expected idempotent no-op sync, got %+v reloads=%d", res2, reloads)
	}
	if len(res2.Unchanged) != 3 {
		t.Fatalf("expected 3 unchanged files, got %v", res2.Unchanged)
	}

	// 3. Reload failure is non-fatal (files still written).
	cfg.Profiles = cfg.Profiles[:1] // drop vpn
	res3, err := Sync(cfg, SyncOptions{
		RulesDir: dir,
		ReloadFn: func() error { return errors.New("ananicy-cpp inactive") },
	})
	if err != nil {
		t.Fatalf("Sync #3 should treat reload error as non-fatal, got %v", err)
	}
	if !slices.Equal(res3.Removed, []string{"99-unfaird-vpn.rules"}) || res3.Reloaded || res3.ReloadSkipped == "" {
		t.Fatalf("unexpected Sync #3 result: %+v", res3)
	}

	// 4. Clean removes all remaining managed files and leaves userFile untouched.
	cleanRes, err := Clean(dir, "ananicy-cpp", opts)
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	wantCleaned := []string{"99-unfaird-compositor.rules", "99-unfaird-osu.rules"}
	if !slices.Equal(cleanRes.Removed, wantCleaned) || !cleanRes.Reloaded || reloads != 2 {
		t.Fatalf("unexpected Clean result: %+v reloads=%d", cleanRes, reloads)
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("Clean must never delete hand-written user file: %v", err)
	}
}

func TestSyncQuietIfAbsent(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	cfg := &config.GlobalConfig{
		Ananicy: config.AnanicyConfig{RulesDir: missingDir},
	}

	res, err := Sync(cfg, SyncOptions{QuietIfAbsent: true})
	if err != nil {
		t.Fatalf("Sync QuietIfAbsent returned error: %v", err)
	}
	if !res.DirAbsent || res.Changed() {
		t.Fatalf("expected DirAbsent=true with no changes, got %+v", res)
	}

	if _, err := Sync(cfg, SyncOptions{QuietIfAbsent: false}); err == nil {
		t.Fatal("expected error when rules dir does not exist and QuietIfAbsent=false")
	}
}
