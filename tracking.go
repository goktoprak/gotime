package main

import (
	"context"
	"errors"
	"log"
	"sync"
)

// Adding and refreshing shows. Each operation finds the API key, fetches from
// TMDB, then writes to the store. None of them fetches inside a transaction:
// that would hold the pool's only connection, and every page would wait for
// TMDB.
//
// The reasons a handler tells apart are errNoAPIKey, errAlreadyTracked,
// errNotFound and errTMDB.

// refreshConcurrency is how many shows refresh-all works on at once. A show
// makes one TMDB request at a time, so this is as many as the client lets
// through together. More would only queue there.
const refreshConcurrency = maxInFlight

// errNoAPIKey is an add or a refresh with no TMDB key stored to do it with.
var errNoAPIKey = errors.New("no TMDB API key set")

// requireAPIKey is where every add and refresh gets its key, so that having
// none is the same error for all of them. The settings page asks the store
// itself: there, no key is an ordinary answer.
func (a *App) requireAPIKey(ctx context.Context) (string, error) {
	apiKey, err := a.store.APIKey(ctx)
	if err != nil {
		return "", err
	}
	if apiKey == "" {
		return "", errNoAPIKey
	}
	return apiKey, nil
}

// track adds the show TMDB knows by this id. Whether it is already tracked is
// checked twice: here, to save a pointless fetch, and again in InsertShow, in
// case someone else added it during the fetch. Both answer errAlreadyTracked.
func (a *App) track(ctx context.Context, tmdbID int64) (Show, error) {
	apiKey, err := a.requireAPIKey(ctx)
	if err != nil {
		return Show{}, err
	}
	tracked, err := a.store.IsTracked(ctx, tmdbID)
	if err != nil {
		return Show{}, err
	}
	if tracked {
		return Show{}, errAlreadyTracked
	}

	// Fetch everything before writing anything: a TMDB failure here must
	// not leave a tracked-but-empty show that can never be re-added.
	fetched, err := a.tmdb.FetchShow(ctx, tmdbID, apiKey)
	if err != nil {
		return Show{}, err
	}
	return a.store.InsertShow(ctx, fetched)
}

// refresh is refreshOne with the API key looked up first.
func (a *App) refresh(ctx context.Context, showID int64) error {
	apiKey, err := a.requireAPIKey(ctx)
	if err != nil {
		return err
	}
	return a.refreshOne(ctx, showID, apiKey)
}

// refreshTracked refreshes every tracked show. One that fails does not stop
// the others, so it is logged here, by name, and counted. The error is for a
// run that could not start.
func (a *App) refreshTracked(ctx context.Context) (refreshed, failed int, err error) {
	apiKey, err := a.requireAPIKey(ctx)
	if err != nil {
		return 0, 0, err
	}
	shows, err := a.store.ListShows(ctx)
	if err != nil {
		return 0, 0, err
	}

	// Several shows at a time. The requests they make are already capped
	// process-wide inside the TMDB client, so this widens the pipe without
	// changing how hard TMDB is hit - it just stops each show waiting for
	// the one before it. Whoever clicked is holding a connection open for
	// the whole run, and a reverse proxy will not wait forever.
	//
	// The slot is taken before the goroutine is spawned, so a long list
	// queues in this loop rather than in memory: refreshConcurrency
	// goroutines at a time, not one per show. Each one writes a single
	// element of errs and reads nothing, so there is no shared state to
	// guard - the counts are a pass over the results once every goroutine
	// has stopped.
	var (
		wg        sync.WaitGroup
		errs      = make([]error, len(shows))
		slots     = make(chan struct{}, refreshConcurrency)
		attempted int
	)
queue:
	for i, show := range shows {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			// Whoever clicked is gone; nothing left to report to, so stop
			// handing out work. What is already running still finishes.
			break queue
		}
		attempted++
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			errs[i] = a.refreshOne(ctx, show.ID, apiKey)
		}()
	}
	wg.Wait()

	// Only as far as attempted: past it, errs holds untouched zero values
	// for shows that were never started, which are not successes.
	for i, err := range errs[:attempted] {
		if err != nil {
			log.Printf("refreshing %q: %v", shows[i].Name, err)
			failed++
			continue
		}
		refreshed++
	}
	return refreshed, failed, nil
}

// refreshOne re-reads one show from TMDB and applies it, preserving watched
// marks. Shared by the single-show and refresh-all actions. It is given the
// key, so refresh-all reads that once for the whole run, not once per show.
//
// The show is read whole for one field. Store.Show is the only lookup a show
// id needs, so an id that isn't a show fails here the same way it fails
// everywhere else, and there is no second not-found path to keep in step.
func (a *App) refreshOne(ctx context.Context, showID int64, apiKey string) error {
	show, err := a.store.Show(ctx, showID)
	if err != nil {
		return err
	}
	fetched, err := a.tmdb.FetchShow(ctx, show.TMDBID, apiKey)
	if err != nil {
		return err
	}
	_, err = a.store.ApplyRefresh(ctx, showID, fetched)
	return err
}
