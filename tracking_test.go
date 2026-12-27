package main

import (
	"errors"
	"sync/atomic"
	"testing"
)

// handlers_test.go proves what these operations look like on a page. What is
// left for here is what no page can show: that TMDB was never asked.

func TestNothingIsFetchedWithoutAnAPIKey(t *testing.T) {
	tmdb, requests := fakeTMDB(t, 1, -1, 0)
	app := &App{store: testStore(t), tmdb: tmdb}
	show := seedFullShow(t, app)

	// The key comes before anything about the show, so having none is also
	// the answer for one already tracked and for an id that is no show.
	_, adding := app.track(ctx(), 1)
	_, addingTracked := app.track(ctx(), show.TMDBID)
	_, _, refreshingAll := app.refreshTracked(ctx())
	for name, err := range map[string]error{
		"adding":                     adding,
		"adding a tracked show":      addingTracked,
		"refreshing":                 app.refresh(ctx(), show.ID),
		"refreshing an unknown show": app.refresh(ctx(), 999),
		"refreshing all":             refreshingAll,
	} {
		if !errors.Is(err, errNoAPIKey) {
			t.Errorf("%s: err = %v, want %v", name, err, errNoAPIKey)
		}
	}
	if got := atomic.LoadInt32(requests); got != 0 {
		t.Errorf("made %d requests to TMDB, want 0", got)
	}
}

// Without the check before the fetch the answer would be the same, from
// InsertShow, so only the requests tell whether it ran.
func TestAddingATrackedShowDoesNotAskTMDB(t *testing.T) {
	tmdb, requests := fakeTMDB(t, 1, -1, 0)
	app := &App{store: testStore(t), tmdb: tmdb}
	show := seedFullShow(t, app)
	if err := app.store.SetAPIKey(ctx(), "good-key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	if _, err := app.track(ctx(), show.TMDBID); !errors.Is(err, errAlreadyTracked) {
		t.Errorf("err = %v, want %v", err, errAlreadyTracked)
	}
	if got := atomic.LoadInt32(requests); got != 0 {
		t.Errorf("made %d requests to TMDB, want 0", got)
	}
}
