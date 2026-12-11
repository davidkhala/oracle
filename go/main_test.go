package main

import (
	"net/url"
	"strings"
	"testing"
)

func mapGetenv(env map[string]string) func(string) string {
	return func(key string) string {
		return env[key]
	}
}

func TestBuildDSN(t *testing.T) {
	t.Run("direct ORACLE_DSN override", func(t *testing.T) {
		want := "oracle://scott:tiger@db.example.com:1522/orclpdb1"
		got, err := buildDSN(mapGetenv(map[string]string{
			"ORACLE_DSN":  "  " + want + "  ",
			"ORACLE_USER": "ignored",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("all component env vars", func(t *testing.T) {
		got, err := buildDSN(mapGetenv(map[string]string{
			"ORACLE_USER":     "app_user",
			"ORACLE_PASSWORD": "secret",
			"ORACLE_HOST":     "10.0.0.5",
			"ORACLE_PORT":     "1522",
			"ORACLE_SERVICE":  "FREEPDB1",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("url.Parse(%q) failed: %v", got, err)
		}
		if u.Scheme != "oracle" || u.Host != "10.0.0.5:1522" || u.Path != "/FREEPDB1" {
			t.Fatalf("unexpected parsed URL %+v from %q", u, got)
		}
		if u.User.Username() != "app_user" {
			t.Fatalf("got user %q, want app_user", u.User.Username())
		}
		pw, ok := u.User.Password()
		if !ok || pw != "secret" {
			t.Fatalf("got password %q (ok=%v), want secret", pw, ok)
		}
	})

	t.Run("default host and port", func(t *testing.T) {
		got, err := buildDSN(mapGetenv(map[string]string{
			"ORACLE_USER":     "scott",
			"ORACLE_PASSWORD": "tiger",
			"ORACLE_SERVICE":  "orcl",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("url.Parse(%q) failed: %v", got, err)
		}
		if u.Host != "localhost:1521" || u.Path != "/orcl" {
			t.Fatalf("got host=%q path=%q, want localhost:1521 and /orcl", u.Host, u.Path)
		}
	})

	t.Run("ORACLE_SERVICE_NAME fallback", func(t *testing.T) {
		got, err := buildDSN(mapGetenv(map[string]string{
			"ORACLE_USER":         "scott",
			"ORACLE_PASSWORD":     "tiger",
			"ORACLE_SERVICE_NAME": "pdb1",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("url.Parse(%q) failed: %v", got, err)
		}
		if u.Path != "/pdb1" {
			t.Fatalf("got path %q, want /pdb1", u.Path)
		}
	})

	t.Run("ORACLE_SID without ORACLE_SERVICE", func(t *testing.T) {
		got, err := buildDSN(mapGetenv(map[string]string{
			"ORACLE_USER":     "scott",
			"ORACLE_PASSWORD": "tiger",
			"ORACLE_SID":      "ORCLCDB",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("url.Parse(%q) failed: %v", got, err)
		}
		if u.Query().Get("SID") != "ORCLCDB" {
			t.Fatalf("got query %q, want SID=ORCLCDB", u.RawQuery)
		}
	})

	t.Run("special characters in password", func(t *testing.T) {
		rawPass := "p@ss:w/rd#1%2"
		got, err := buildDSN(mapGetenv(map[string]string{
			"ORACLE_USER":     "scott",
			"ORACLE_PASSWORD": rawPass,
			"ORACLE_SERVICE":  "orcl",
		}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("url.Parse(%q) failed: %v", got, err)
		}
		pw, ok := u.User.Password()
		if !ok || pw != rawPass {
			t.Fatalf("got password %q (ok=%v), want %q (dsn=%q)", pw, ok, rawPass, got)
		}
	})

	t.Run("missing required variables", func(t *testing.T) {
		_, err := buildDSN(mapGetenv(map[string]string{}))
		if err == nil {
			t.Fatal("expected error for missing env vars, got nil")
		}
		msg := err.Error()
		for _, want := range []string{"ORACLE_USER", "ORACLE_PASSWORD", "ORACLE_SERVICE"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("error %q should mention %q", msg, want)
			}
		}
	})

	t.Run("invalid ORACLE_PORT", func(t *testing.T) {
		for _, port := range []string{"abc", "0", "-1", "65536"} {
			_, err := buildDSN(mapGetenv(map[string]string{
				"ORACLE_USER":     "scott",
				"ORACLE_PASSWORD": "tiger",
				"ORACLE_SERVICE":  "orcl",
				"ORACLE_PORT":     port,
			}))
			if err == nil {
				t.Fatalf("expected error for ORACLE_PORT=%q, got nil", port)
			}
		}
	})
}
