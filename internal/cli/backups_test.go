package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/agilercloud/cli/internal/api"
)

// failingReader emits some bytes, then errors. Simulates a mid-stream
// network drop after the response headers have already been received.
type failingReader struct {
	data []byte
	pos  int
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	if r.pos >= len(r.data) {
		return n, r.err
	}
	return n, nil
}

// TestWriteStreamAtomicLeavesExistingFileOnFailure verifies that an
// interrupted download does not damage the user's existing file.
func TestWriteStreamAtomicLeavesExistingFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "out.bin")

	if err := os.WriteFile(dst, []byte("original-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	boom := errors.New("network reset")
	src := &failingReader{data: []byte("partial-"), err: boom}

	if _, err := writeStreamAtomic(dst, src); err == nil {
		t.Fatal("expected error from failing reader, got nil")
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read destination: %v", err)
	}
	if string(got) != "original-content" {
		t.Errorf("destination corrupted: got %q, want %q", string(got), "original-content")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".agiler-download-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

// TestWriteStreamAtomicSuccessReplacesFile verifies the happy path:
// existing file is replaced by the new content after the copy succeeds.
func TestWriteStreamAtomicSuccessReplacesFile(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "out.bin")

	if err := os.WriteFile(dst, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	n, err := writeStreamAtomic(dst, strings.NewReader("new-content"))
	if err != nil {
		t.Fatalf("writeStreamAtomic: %v", err)
	}
	if n != int64(len("new-content")) {
		t.Errorf("byte count = %d, want %d", n, len("new-content"))
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read destination: %v", err)
	}
	if string(got) != "new-content" {
		t.Errorf("destination = %q, want %q", string(got), "new-content")
	}
}

// TestWriteStreamAtomicCreatesNewFile verifies the helper works when
// there is no pre-existing file at outputPath.
func TestWriteStreamAtomicCreatesNewFile(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "out.bin")

	if _, err := writeStreamAtomic(dst, strings.NewReader("hello")); err != nil {
		t.Fatalf("writeStreamAtomic: %v", err)
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read destination: %v", err)
	}
	if string(got) != "hello" {
		t.Errorf("destination = %q, want %q", string(got), "hello")
	}
}

// Compile-time check that failingReader satisfies io.Reader.
var _ io.Reader = (*failingReader)(nil)

func TestRunBackupDownloadPreservesDestinationOnStreamFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/proj-1/backups/backup-1/database" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", "64")
		_, _ = w.Write([]byte("partial"))
	}))
	t.Cleanup(server.Close)

	destination := filepath.Join(t.TempDir(), "backup.sql")
	if err := os.WriteFile(destination, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, _, _ := newTestApp(t)
	a.API = api.NewClient(server.URL, "test-key", api.Options{})
	err := runBackupDownload(context.Background(), a, BackupDownloadOptions{
		ProjectID:  "proj-1",
		BackupID:   "backup-1",
		Kind:       api.BackupDatabase,
		OutputPath: destination,
	})
	if err == nil {
		t.Fatal("expected interrupted backup download to fail")
	}
	got, readErr := os.ReadFile(destination)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != "original" {
		t.Fatalf("destination = %q, want original", got)
	}
}

func TestBackupPolicySet(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want map[string]any
	}{
		{"window at midnight", []string{"--window-start-hour-utc", "0"}, map[string]any{"window_start_hour_utc": float64(0)}},
		{"all fields", []string{"--frequency-days", "7", "--retention-days", "14", "--window-start-hour-utc", "23"},
			map[string]any{"frequency_days": float64(7), "retention_days": float64(14), "window_start_hour_utc": float64(23)}},
		{"window omitted", []string{"--retention-days", "14"}, map[string]any{"retention_days": float64(14)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/v1/projects/proj-1/backups/policy" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"frequency_days":1,"retention_days":30,"window_start_hour_utc":2}`))
			}))
			defer srv.Close()
			a, out, _ := newTestApp(t)
			a.API = api.NewClient(srv.URL, "test-key", api.Options{})
			cmd := newBackupsCmd(a)
			cmd.SetArgs(append([]string{"policy", "set"}, tc.args...))
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(body, tc.want) {
				t.Fatalf("body = %#v, want %#v", body, tc.want)
			}
			if !strings.Contains(out.String(), "Window: 02:00-04:00 UTC") {
				t.Fatalf("output = %q", out.String())
			}
		})
	}
	t.Run("no flags", func(t *testing.T) {
		a, _, _ := newTestApp(t) // No API client: the command must fail before sending.
		cmd := newBackupsCmd(a)
		cmd.SetArgs([]string{"policy", "set"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--window-start-hour-utc") {
			t.Fatalf("error = %v", err)
		}
	})
}
