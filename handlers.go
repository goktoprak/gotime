package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// App is the store and the TMDB client, and the HTTP layer over them: a
// handler extracts arguments, calls the store or an operation in tracking.go,
// and renders. Deciding anything about categories or watched marks is the
// store's job; talking to TMDB is the client's.
type App struct {
	store *Store
	tmdb  *TMDB
}

// tabCookie remembers which dashboard tab was last open. A cookie rather
// than local storage, so the server renders the right tab on first paint.
const tabCookie = "gotime_tab"

// ---------- dashboard ----------

type tab struct {
	Category Category
	Count    int
	Active   bool
}

// entry is one show on the dashboard.
type entry struct {
	Show
	Progress
}

// NextAired reports whether the next episode can be watched already.
func (e entry) NextAired() bool { return hasAired(e.Show, e.Next.Episode, today()) }

type indexData struct {
	Tabs     []tab
	Active   Category
	Shows    []entry
	HasShows bool
	Notice   Message
}

func (a *App) index(w http.ResponseWriter, r *http.Request) {
	shows, err := a.store.ListShows(r.Context())
	if err != nil {
		a.serverError(w, r, err)
		return
	}

	active := a.activeTab(r)
	progress, err := a.store.Progress(r.Context(), active)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: tabCookie, Value: string(active), Path: "/",
		MaxAge: int((365 * 24 * time.Hour).Seconds()), SameSite: http.SameSiteLaxMode,
	})

	data := indexData{Active: active, HasShows: len(shows) > 0, Notice: takeFlash(w, r)}
	counts := map[Category]int{}
	for _, show := range shows {
		counts[show.Category]++
		if show.Category == active {
			data.Shows = append(data.Shows, entry{show, progress[show.ID]})
		}
	}
	for _, category := range AllCategories {
		data.Tabs = append(data.Tabs, tab{
			Category: category,
			Count:    counts[category],
			Active:   category == active,
		})
	}

	render(w, http.StatusOK, "index.html", data)
}

// activeTab reads the tab from the query string, falling back to the
// remembered one and then to Watching. Anything unparseable falls back
// rather than throwing the dashboard off.
func (a *App) activeTab(r *http.Request) Category {
	if c, ok := ParseCategory(r.URL.Query().Get("tab")); ok {
		return c
	}
	if cookie, err := r.Cookie(tabCookie); err == nil {
		if c, ok := ParseCategory(cookie.Value); ok {
			return c
		}
	}
	return Watching
}

// ---------- show detail ----------

type showData struct {
	Detail ShowDetail
	Notice Message
}

func (a *App) showPage(w http.ResponseWriter, r *http.Request) {
	showID, ok := pathID(w, r, "id")
	if !ok {
		return
	}

	detail, err := a.store.Detail(r.Context(), showID)
	if err != nil {
		a.storeError(w, r, err)
		return
	}

	render(w, http.StatusOK, "show.html", showData{Detail: detail, Notice: takeFlash(w, r)})
}

// ---------- adding a show ----------

type addData struct {
	TMDBID string
	Notice Message
}

// The answer to an add of a show already on the list, whether it was there
// before the fetch or someone else added it during it.
const alreadyTrackedMsg = "That show is already tracked."

func (a *App) addPage(w http.ResponseWriter, r *http.Request) {
	render(w, http.StatusOK, "add.html", addData{Notice: takeFlash(w, r)})
}

func (a *App) addShow(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.FormValue("tmdb_id"))

	// A blank field, a non-number, and 0 are all rejected.
	tmdbID, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || tmdbID == 0 {
		a.addFailed(w, http.StatusBadRequest, raw, "Please enter a valid TMDB ID.")
		return
	}

	show, err := a.track(r.Context(), tmdbID)
	switch {
	case errors.Is(err, errNoAPIKey):
		a.addFailed(w, http.StatusBadRequest, raw,
			"No TMDB API key set - add one in Settings first.")
	case errors.Is(err, errAlreadyTracked):
		a.addFailed(w, http.StatusConflict, raw, alreadyTrackedMsg)
	case errors.Is(err, errTMDB):
		log.Printf("adding tmdb id %d: %v", tmdbID, err)
		a.addFailed(w, http.StatusBadGateway, raw, tmdbMessage(err))
	case err != nil:
		a.serverError(w, r, err)
	default:
		setFlash(w, successMsg("Added “"+show.Name+"”."))
		http.Redirect(w, r, fmt.Sprintf("/show/%d", show.ID), http.StatusSeeOther)
	}
}

// addFailed re-renders the add form with the entered id still in the field.
func (a *App) addFailed(w http.ResponseWriter, status int, raw, msg string) {
	render(w, status, "add.html", addData{TMDBID: raw, Notice: errorMsg(msg)})
}

// ---------- settings ----------

type settingsData struct {
	HasKey    bool
	MaskedKey string
	Notice    Message
}

func (a *App) settingsPage(w http.ResponseWriter, r *http.Request) {
	key, err := a.store.APIKey(r.Context())
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	render(w, http.StatusOK, "settings.html", settingsData{
		HasKey:    key != "",
		MaskedKey: maskAPIKey(key),
		Notice:    takeFlash(w, r),
	})
}

func (a *App) setAPIKey(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.FormValue("api_key"))
	if key == "" {
		setFlash(w, errorMsg("Please enter an API key."))
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}

	// A key TMDB won't accept is the user's problem, not a bad gateway, so
	// it's reported as a plain message rather than an upstream failure.
	if err := a.tmdb.ValidateKey(r.Context(), key); err != nil {
		log.Printf("validating api key: %v", err)
		setFlash(w, errorMsg(tmdbMessage(err)))
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}

	if err := a.store.SetAPIKey(r.Context(), key); err != nil {
		a.serverError(w, r, err)
		return
	}
	setFlash(w, successMsg("API key saved."))
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (a *App) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	if err := a.store.ClearAPIKey(r.Context()); err != nil {
		a.serverError(w, r, err)
		return
	}
	setFlash(w, successMsg("API key removed."))
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

// export serves a consistent snapshot of the database as a downloadable
// file, for use as a manual backup.
func (a *App) export(w http.ResponseWriter, r *http.Request) {
	// VACUUM INTO refuses to overwrite, so it needs a path that does not
	// exist yet - hence a fresh directory rather than a temp file.
	dir, err := os.MkdirTemp("", "gotime-export-")
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	defer os.RemoveAll(dir)

	path := filepath.Join(dir, "gotime.db")
	if err := a.store.Snapshot(r.Context(), path); err != nil {
		a.serverError(w, r, err)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	defer file.Close()

	filename := "gotime-backup-" + time.Now().Format("20060102-150405") + ".db"
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, filename, time.Now(), file)
}

// ---------- refreshing ----------

func (a *App) refreshShow(w http.ResponseWriter, r *http.Request) {
	showID, ok := pathID(w, r, "id")
	if !ok {
		return
	}

	err := a.refresh(r.Context(), showID)
	switch {
	case errors.Is(err, errNotFound):
		a.storeError(w, r, err)
		return
	case errors.Is(err, errNoAPIKey):
		setFlash(w, errorMsg("No TMDB API key set."))
	case err != nil:
		log.Printf("refreshing show %d: %v", showID, err)
		setFlash(w, errorMsg("Refresh failed. "+tmdbMessage(err)))
	default:
		setFlash(w, successMsg("Metadata refreshed."))
	}
	http.Redirect(w, r, fmt.Sprintf("/show/%d", showID), http.StatusSeeOther)
}

func (a *App) refreshAll(w http.ResponseWriter, r *http.Request) {
	refreshed, failed, err := a.refreshTracked(r.Context())
	if errors.Is(err, errNoAPIKey) {
		setFlash(w, errorMsg("No TMDB API key set."))
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}

	msg := fmt.Sprintf("Refreshed %d show%s.", refreshed, plural(refreshed))
	if failed != 0 {
		msg += fmt.Sprintf(" %d failed.", failed)
	}
	// Info, not success: this line can carry failures.
	setFlash(w, infoMsg(msg))
	http.Redirect(w, r, "/settings", http.StatusSeeOther)
}

func (a *App) deleteShow(w http.ResponseWriter, r *http.Request) {
	showID, ok := pathID(w, r, "id")
	if !ok {
		return
	}
	if err := a.store.DeleteShow(r.Context(), showID); err != nil {
		a.serverError(w, r, err)
		return
	}
	setFlash(w, successMsg("Show deleted."))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---------- marking watched ----------
//
// The three actions htmx drives. Each answers with what its change touched,
// marked for out-of-band swaps, so the open season panels and the scroll
// position survive a click. A POST without htmx's header gets a
// redirect and a full re-render instead, which lands on exactly the same
// state. With JavaScript off, only the season and show buttons send one: an
// episode's checkbox is not in a form.

// watchAction is all three: extract the id, mutate, and answer with what
// the mutation says it touched. The store decides how much that is - one
// season for an episode or a season mark, every season for a show mark.
//
// swapLists is false for a single tick. The browser already shows that box
// as it should be, and replacing the list would replace the box in use: a
// second click on it is lost, and so is the keyboard focus.
func (a *App) watchAction(w http.ResponseWriter, r *http.Request, swapLists bool,
	mutate func(context.Context, int64) (WatchUpdate, error)) {

	id, ok := pathID(w, r, "id")
	if !ok {
		return
	}

	// A mark is saved even if the browser has gone: it could not tell the user
	// that the tick was lost.
	update, err := mutate(context.WithoutCancel(r.Context()), id)
	if err != nil {
		a.storeError(w, r, err)
		return
	}
	if !isHTMX(r) {
		a.redirectToShow(w, r, update.Show.ID)
		return
	}

	parts := []fragment{
		{"category-badge", badgeFragment{Show: update.Show, OOB: true}},
		{"notice", noticeFragment{OOB: true}},
	}
	// Progress line and episode list per touched season: the list carries
	// the checkboxes, the line the "3 / 10 watched" above them.
	for _, season := range update.Seasons {
		data := seasonFragment{SeasonDetail: season, OOB: true}
		parts = append(parts, fragment{"season-progress", data})
		if swapLists {
			parts = append(parts, fragment{"episode-list", data})
		}
	}
	renderFragments(w, parts...)
}

// setEpisodeWatched stores what the checkbox shows. A browser sends a
// checkbox's value only while it is ticked, so no value means unwatched.
func (a *App) setEpisodeWatched(w http.ResponseWriter, r *http.Request) {
	watched := r.FormValue("watched") != ""
	a.watchAction(w, r, false, func(ctx context.Context, episodeID int64) (WatchUpdate, error) {
		return a.store.SetEpisodeWatched(ctx, episodeID, watched)
	})
}

func (a *App) markSeason(w http.ResponseWriter, r *http.Request) {
	a.watchAction(w, r, true, a.store.MarkSeason)
}

func (a *App) markShow(w http.ResponseWriter, r *http.Request) {
	a.watchAction(w, r, true, a.store.MarkShow)
}

// ---------- failure paths ----------

// storeError renders a store failure: a missing row as the 404 page,
// anything else as a server error. The browser shows a tick before it is
// saved, so after a failed mark the page is wrong until it reloads. An error
// status is what makes the script in show.html reload it.
func (a *App) storeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errNotFound) {
		render(w, http.StatusNotFound, "not_found.html", nil)
		return
	}
	a.serverError(w, r, err)
}

func (a *App) serverError(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
	// What the user reads when the server fails. The error itself is only logged.
	http.Error(w, "Something went wrong. Check the server log.", http.StatusInternalServerError)
}

func (a *App) notFoundPage(w http.ResponseWriter, r *http.Request) {
	render(w, http.StatusNotFound, "not_found.html", nil)
}

// ---------- small helpers ----------

// pathID reads a numeric path segment, answering 404 for anything else.
func pathID(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil {
		render(w, http.StatusNotFound, "not_found.html", nil)
		return 0, false
	}
	return id, true
}

func isHTMX(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

func (a *App) redirectToShow(w http.ResponseWriter, r *http.Request, showID int64) {
	http.Redirect(w, r, fmt.Sprintf("/show/%d", showID), http.StatusSeeOther)
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
