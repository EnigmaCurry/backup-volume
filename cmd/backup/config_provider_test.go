package main

import (
	"os"
	"reflect"
	"testing"
	"time"
)

func TestBackupRestartReadyTimeoutConfig(t *testing.T) {
	none := func(string) (string, bool) { return "", false }
	c, err := loadConfig(none)
	if err != nil {
		t.Fatalf("unexpected error loading defaults: %v", err)
	}
	if c.BackupRestartReadyTimeout != 2*time.Minute {
		t.Errorf("expected default timeout 2m, got %s", c.BackupRestartReadyTimeout)
	}

	c, err = loadConfig(func(key string) (string, bool) {
		if key == "BACKUP_RESTART_READY_TIMEOUT" {
			return "30s", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("unexpected error loading override: %v", err)
	}
	if c.BackupRestartReadyTimeout != 30*time.Second {
		t.Errorf("expected timeout 30s, got %s", c.BackupRestartReadyTimeout)
	}
}

func TestSource(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		expectError    bool
		expectedOutput map[string]string
	}{
		{
			"default",
			"testdata/default.env",
			false,
			map[string]string{
				"FOO": "bar",
				"BAZ": "qux",
			},
		},
		{
			"not found",
			"testdata/nope.env",
			true,
			nil,
		},
		{
			"braces",
			"testdata/braces.env",
			false,
			map[string]string{
				"FOO": "qux",
				"BAR": "xxx",
				"BAZ": "",
			},
		},
		{
			"expansion",
			"testdata/expansion.env",
			false,
			map[string]string{
				"BAR": "xxx",
				"FOO": "xxx",
				"BAZ": "xxx",
				"QUX": "yyy",
			},
		},
		{
			"comments",
			"testdata/comments.env",
			false,
			map[string]string{
				"BAR": "xxx",
				"BAZ": "yyy",
			},
		},
	}

	os.Setenv("QUX", "yyy")
	defer os.Unsetenv("QUX")

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := source(test.input)
			if (err != nil) != test.expectError {
				t.Errorf("Unexpected error value %v", err)
			}
			if !reflect.DeepEqual(test.expectedOutput, result) {
				t.Errorf("Expected %v, got %v", test.expectedOutput, result)
			}
		})
	}
}
