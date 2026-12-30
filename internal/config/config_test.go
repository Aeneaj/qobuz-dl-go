package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteReadINI_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.ini")

	kv := map[string]string{
		"email":           "user@example.com",
		"default_quality": "6",
		"no_m3u":          "false",
		"secrets":         "sec1,sec2,sec3",
		"folder_format":   "{artist} - {album}",
	}
	if err := writeINI(path, kv); err != nil {
		t.Fatalf("writeINI: %v", err)
	}

	got, err := readINI(path)
	if err != nil {
		t.Fatalf("readINI: %v", err)
	}

	for k, want := range kv {
		if got[k] != want {
			t.Errorf("key %q: got %q, want %q", k, got[k], want)
		}
	}
}

func TestReadINI_IgnoresComments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.ini")
	content := "[DEFAULT]\n# this is a comment\n; also a comment\nemail = test@test.com\n"
	os.WriteFile(path, []byte(content), 0644)

	got, err := readINI(path)
	if err != nil {
		t.Fatal(err)
	}
	if got["email"] != "test@test.com" {
		t.Errorf("email = %q", got["email"])
	}
	if _, ok := got["# this is a comment"]; ok {
		t.Error("comment was parsed as key")
	}
}

func TestReadINI_CaseInsensitiveKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.ini")
	os.WriteFile(path, []byte("[DEFAULT]\nEMAIL = upper@case.com\n"), 0644)
	got, _ := readINI(path)
	if got["email"] != "upper@case.com" {
		t.Errorf("expected lowercase key, got %v", got)
	}
}

func TestLoad_ParsesSecretsCSV(t *testing.T) {
	dir := t.TempDir()

	// os.UserConfigDir prefers $XDG_CONFIG_HOME on Linux and falls back to
	// $HOME/.config. CI runners may have XDG_CONFIG_HOME set, so overriding
	// HOME alone is not enough — pin both for test isolation.
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))

	cfgDir := filepath.Join(dir, ".config", "qobuz-dl")
	os.MkdirAll(cfgDir, 0755)

	content := "[DEFAULT]\n" +
		"email = \npassword = \nuser_id = \nuser_auth_token = \n" +
		"default_folder = Qobuz Downloads\ndefault_quality = 6\n" +
		"default_limit = 20\nno_m3u = false\nalbums_only = false\n" +
		"no_fallback = false\nog_cover = false\nembed_art = false\n" +
		"no_cover = false\nno_database = false\nsmart_discography = false\n" +
		"app_id = 123456789\nsecrets = secret1,secret2,secret3\n" +
		"private_key = mykey\n" +
		"folder_format = {artist} - {album}\ntrack_format = {tracknumber}. {tracktitle}\n"
	os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte(content), 0644)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Secrets) != 3 {
		t.Errorf("expected 3 secrets, got %d: %v", len(cfg.Secrets), cfg.Secrets)
	}
	if cfg.Secrets[0] != "secret1" {
		t.Errorf("first secret = %q", cfg.Secrets[0])
	}
	if cfg.AppID != "123456789" {
		t.Errorf("AppID = %q", cfg.AppID)
	}
	if cfg.DefaultQuality != 6 {
		t.Errorf("DefaultQuality = %d", cfg.DefaultQuality)
	}
}

func TestSaveToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.ini")
	initial := map[string]string{
		"user_id":         "",
		"user_auth_token": "",
		"email":           "test@test.com",
	}
	writeINI(path, initial)

	if err := SaveToken(path, "777", "newtoken123"); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}

	got, _ := readINI(path)
	if got["user_auth_token"] != "newtoken123" {
		t.Errorf("user_auth_token = %q", got["user_auth_token"])
	}
	if got["user_id"] != "777" {
		t.Errorf("user_id = %q", got["user_id"])
	}
	// Original values preserved
	if got["email"] != "test@test.com" {
		t.Errorf("email was lost: %q", got["email"])
	}
}

func TestConfigDir_XDGPrecedence(t *testing.T) {
	// Isolate HOME so os.UserConfigDir's platform-specific fallback is
	// deterministic across CI runners.
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	t.Run("absolute XDG_CONFIG_HOME takes precedence", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)

		got := ConfigDir()
		want := filepath.Join(xdg, "qobuz-dl")
		if got != want {
			t.Errorf("ConfigDir() = %q, want %q", got, want)
		}
	})

	t.Run("relative XDG_CONFIG_HOME is ignored per spec", func(t *testing.T) {
		// The XDG Base Directory Spec requires absolute paths — a relative
		// value must be treated as unset. ConfigDir should fall through to
		// os.UserConfigDir, which under an isolated HOME lives inside homeDir.
		t.Setenv("XDG_CONFIG_HOME", "relative/path")

		got := ConfigDir()
		if strings.Contains(got, "relative/path") {
			t.Fatalf("ConfigDir() honoured a relative XDG value: %q", got)
		}
		if !strings.HasPrefix(got, homeDir) {
			t.Errorf("ConfigDir() = %q, expected fallback under HOME %q", got, homeDir)
		}
	})

	t.Run("empty XDG_CONFIG_HOME falls through", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", "")

		got := ConfigDir()
		if !strings.HasPrefix(got, homeDir) {
			t.Errorf("ConfigDir() = %q, expected fallback under HOME %q", got, homeDir)
		}
	})
}

func TestLoad_Workers(t *testing.T) {
	// Fresh config: 'workers' is written on setup and must round-trip so
	// the value survives a Load() call. Also verifies missing/absent values
	// fall back to 0 (letting the downloader apply its own default).
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	cfgDir := filepath.Join(dir, ".config", "qobuz-dl")
	os.MkdirAll(cfgDir, 0755)
	cfgFile := filepath.Join(cfgDir, "config.ini")

	cases := []struct {
		name    string
		content string
		want    int
	}{
		{"explicit value is parsed", "[DEFAULT]\nworkers = 8\n", 8},
		{"absent key falls back to 0", "[DEFAULT]\nno_m3u = false\n", 0},
		{"invalid value falls back to 0", "[DEFAULT]\nworkers = abc\n", 0},
		{"zero is accepted (downloader will default)", "[DEFAULT]\nworkers = 0\n", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			os.WriteFile(cfgFile, []byte(c.content), 0644)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Workers != c.want {
				t.Errorf("Workers = %d, want %d", cfg.Workers, c.want)
			}
		})
	}
}

func TestWriteINI_StableKeyOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.ini")
	kv := map[string]string{
		"secrets": "s1,s2",
		"app_id":  "123",
		"user_id": "42",
		"email":   "a@b.com", // retired key, not in the ordered list
	}
	writeINI(path, kv)

	data, _ := os.ReadFile(path)
	content := string(data)
	// user_id comes before app_id per the ordered list, whatever order the
	// map iterates in.
	if strings.Index(content, "user_id") > strings.Index(content, "app_id") {
		t.Errorf("expected user_id before app_id in output:\n%s", content)
	}
	// Retired keys are written after the ordered ones, never dropped.
	if strings.Index(content, "email") < strings.Index(content, "app_id") {
		t.Errorf("expected the retired email key after app_id in output:\n%s", content)
	}
}

func TestResolveDir_CreateFlag(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "nope")

	// create=false must not bring the directory into existence.
	if _, err := ResolveDir(missing, false); err == nil {
		t.Fatal("ResolveDir(missing, false) = nil error, want 'directory not found'")
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("ResolveDir(missing, false) created the directory")
	}

	// create=true must.
	got, err := ResolveDir(missing, true)
	if err != nil {
		t.Fatalf("ResolveDir(missing, true): %v", err)
	}
	if got != missing {
		t.Errorf("ResolveDir = %q, want %q", got, missing)
	}
	if info, err := os.Stat(missing); err != nil || !info.IsDir() {
		t.Fatal("ResolveDir(missing, true) did not create the directory")
	}

	// A file is not a directory, whatever the flag says.
	file := filepath.Join(base, "f.txt")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveDir(file, false); err == nil {
		t.Error("ResolveDir(file, false) = nil error, want 'is not a directory'")
	}
}

func TestLoad_DefaultFolderFallback(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "default_folder used when download_dir absent",
			content: "[DEFAULT]\ndefault_folder = /music/qobuz\n",
			want:    "/music/qobuz",
		},
		{
			name:    "download_dir takes precedence over default_folder",
			content: "[DEFAULT]\ndownload_dir = /primary\ndefault_folder = /fallback\n",
			want:    "/primary",
		},
		{
			name:    "default_folder used when download_dir is blank",
			content: "[DEFAULT]\ndownload_dir = \ndefault_folder = /fallback\n",
			want:    "/fallback",
		},
		{
			// What v1.3.5 to v1.5.0 wrote when the user just pressed Enter.
			// Their music is in ./qobuz-downloader, not in this folder.
			name:    "untouched old default is ignored",
			content: "[DEFAULT]\ndownload_dir = \ndefault_folder = Qobuz Downloads\n",
			want:    "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))

			cfgDir := filepath.Join(dir, ".config", "qobuz-dl")
			if err := os.MkdirAll(cfgDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte(tc.content), 0644); err != nil {
				t.Fatal(err)
			}

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.DownloadDir != tc.want {
				t.Errorf("DownloadDir = %q, want %q", cfg.DownloadDir, tc.want)
			}
		})
	}
}
