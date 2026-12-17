// Loaded by TestP2J as a Go build overlay in the local P2J checkout.
package scanner_test

import (
	"context"
	"fmt"
	"github.com/Nomadcxx/plex2jellyfin/internal/scanner"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Nomadcxx/plex2jellyfin/internal/logging"
	"github.com/Nomadcxx/plex2jellyfin/internal/organizer"
	"github.com/Nomadcxx/plex2jellyfin/internal/transfer"
	"github.com/Nomadcxx/plex2jellyfin/internal/video"
	"github.com/Nomadcxx/plex2jellyfin/internal/watcher"
)

type duckHandler struct {
	org     *organizer.Organizer
	library string
}

func (h duckHandler) IsMediaFile(p string) bool { return video.IsVideo(p) }
func (h duckHandler) HandleFileEvent(event watcher.FileEvent) error {
	var result *organizer.OrganizationResult
	var err error
	if filepath.Base(filepath.Dir(filepath.Dir(event.Path))) == "tv" {
		result, err = h.org.OrganizeTVEpisode(event.Path, h.library)
	} else {
		result, err = h.org.OrganizeMovie(event.Path, h.library)
	}
	if err != nil {
		return err
	}
	if !result.Success {
		return fmt.Errorf("import failed: %+v", result)
	}
	return nil
}

func TestDuckImport(t *testing.T) {
	base := os.Getenv("DUCK_IMPORT_TEST")
	if base == "" {
		t.Skip("run from TestP2J")
	}
	paths := []string{filepath.Join(base, "tv"), filepath.Join(base, "movies")}
	library := filepath.Join(base, "library")
	if err := os.Mkdir(library, 0700); err != nil {
		t.Fatal(err)
	}
	org, err := organizer.NewOrganizer([]string{library}, organizer.WithBackend(transfer.BackendNative))
	if err != nil {
		t.Fatal(err)
	}
	h := duckHandler{org, library}
	w, err := watcher.NewWatcher(h, false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err = w.Watch(paths); err != nil {
		t.Fatal(err)
	}
	s := scanner.NewPeriodicScanner(scanner.ScannerConfig{Interval: 50 * time.Millisecond, WatchPaths: paths, Handler: h, Logger: logging.Nop()})
	events, done := s.Subscribe()
	defer done()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go s.Start(ctx)
	for {
		select {
		case ev := <-events:
			if ev.Type == "scan_failed" {
				t.Fatal(ev.Error)
			}
			if ev.Type == "scan_completed" {
				if ev.Total != 2 {
					t.Fatal(ev)
				}
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
