package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testHost is the host httptest makes its requests to.
const testHost = "example.com"

// testApp is the whole app over a throwaway database, with TMDB faked at
// the seam newTMDB already provides: a real client pointed at a real
// server. Nothing here is mocked - the JSON is decoded by the same code
// that decodes TMDB's. It serves the show seedFullShow inserts, so the
// stored show and the upstream one start out identical and a test that
// wants them to differ says so.
func testApp(t *testing.T) (*App, http.Handler) {
	t.Helper()
	return appWithTMDB(t, tmdbServer(t, fullShow()))
}

// appWithTMDB is testApp for the tests that need TMDB to answer something
// of their own - a different show, or a failure.
func appWithTMDB(t *testing.T, server *httptest.Server) (*App, http.Handler) {
	t.Helper()
	app := &App{store: testStore(t), tmdb: newTMDB(server.Client(), server.URL)}
	return app, routes(app, testHost)
}

// tmdbServer is a fake TMDB that reports one show and nothing else.
func tmdbServer(t *testing.T, show *FetchedShow) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveTMDB(w, r, show)
	}))
	t.Cleanup(server.Close)
	return server
}

// serveTMDB answers a request from FetchShow: the show with the seasons asked
// for, each under the name it was asked for by. A season the show does not list
// is left out, as TMDB does.
func serveTMDB(w http.ResponseWriter, r *http.Request, show *FetchedShow) {
	body := showBody(show)
	asked := strings.Split(r.URL.Query().Get("append_to_response"), ",")
	for _, season := range show.Seasons {
		if name := "season/" + itoa(season.Number); slices.Contains(asked, name) {
			body[name] = seasonBody(season)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

// showBody and seasonBody are TMDB's wire shapes, written out by hand
// rather than by reusing tmdb.go's structs. Encoding with the same structs
// the app decodes with would agree about a field read under the wrong name
// and prove nothing; these spell the names TMDB actually sends.
func showBody(show *FetchedShow) map[string]any {
	seasons := make([]map[string]any, len(show.Seasons))
	for i, season := range show.Seasons {
		seasons[i] = map[string]any{
			"season_number": season.Number,
			"name":          season.Name,
			"episode_count": season.EpisodeCount,
		}
	}
	return map[string]any{
		"id":            show.TMDBID,
		"name":          show.Name,
		"overview":      show.Overview,
		"poster_path":   show.PosterPath,
		"backdrop_path": show.BackdropPath,
		"status":        show.TMDBStatus,
		"seasons":       seasons,
	}
}

func seasonBody(season FetchedSeason) map[string]any {
	episodes := make([]map[string]any, len(season.Episodes))
	for i, episode := range season.Episodes {
		episodes[i] = map[string]any{
			"episode_number": episode.Number,
			"name":           episode.Name,
			"air_date":       episode.AirDate,
		}
	}
	return map[string]any{"episodes": episodes}
}

// fullShow is the show the handler tests work with: a poster, a backdrop
// and two seasons. seedFullShow writes it and the fake TMDB reports it, so
// neither can drift from the other.
func fullShow() *FetchedShow {
	return &FetchedShow{
		TMDBID:       1399,
		Name:         "Game of Thrones",
		Overview:     "Nine noble families.",
		PosterPath:   "/poster.jpg",
		BackdropPath: "/backdrop.jpg",
		TMDBStatus:   "Ended",
		Seasons:      []FetchedSeason{fetchedSeason(1, 2), fetchedSeason(2, 3)},
	}
}

// seedFullShow inserts a show with a poster, a backdrop and two seasons.
func seedFullShow(t *testing.T, app *App) Show {
	t.Helper()
	show, err := app.store.InsertShow(ctx(), fullShow())
	if err != nil {
		t.Fatalf("seeding show: %v", err)
	}
	return show
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// post sends a form submission. htmx requests carry the header htmx sets.
func post(t *testing.T, h http.Handler, path string, htmx bool, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// flashPage follows a redirect that set a flash message and returns the
// page the user lands on, with the message on it. A response that set no
// flash cookie simply lands on a page without one, and the assertion that
// wanted the message fails there rather than here.
func flashPage(t *testing.T, h http.Handler, rec *httptest.ResponseRecorder) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, rec.Header().Get("Location"), nil)
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			req.AddCookie(c)
		}
	}
	page := httptest.NewRecorder()
	h.ServeHTTP(page, req)
	return page.Body.String()
}

func TestEveryPageRenders(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	cases := []struct {
		path   string
		status int
		want   string
	}{
		// Nothing is watched yet, so the show sits in the watch list and
		// the default Watching tab is empty.
		{"/", http.StatusOK, "Nothing in Watching yet."},
		{"/?tab=watchlist", http.StatusOK, "Game of Thrones"},
		{"/add", http.StatusOK, "Add a Show"},
		{"/settings", http.StatusOK, "TMDB API Key"},
		{"/show/" + itoa(show.ID), http.StatusOK, "Mark All Watched"},
		{"/show/999", http.StatusNotFound, "doesn't exist"},
		{"/show/not-a-number", http.StatusNotFound, "doesn't exist"},
		{"/nonsense", http.StatusNotFound, "doesn't exist"},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			rec := get(t, handler, c.path)
			if rec.Code != c.status {
				t.Errorf("status = %d, want %d", rec.Code, c.status)
			}
			if !strings.Contains(rec.Body.String(), c.want) {
				t.Errorf("body does not contain %q", c.want)
			}
		})
	}
}

// A show that has never been refreshed has no images at all, and a template
// that assumed otherwise would render a broken URL.
func TestImagesRenderAsRealURLs(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	body := get(t, handler, "/show/"+itoa(show.ID)).Body.String()
	for _, want := range []string{
		"url('https://image.tmdb.org/t/p/w500/poster.jpg')",
		"url('https://image.tmdb.org/t/p/w780/backdrop.jpg')",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("show page does not contain %q", want)
		}
	}

	// The dashboard writes its posters into a src attribute, which the
	// template escaper treats as a different context from url(...) above.
	dash := get(t, handler, "/?tab=watchlist").Body.String()
	if !strings.Contains(dash, `src="https://image.tmdb.org/t/p/w500/poster.jpg"`) {
		t.Error("dashboard poster is not a plain src URL")
	}

	// html/template writes this in place of a URL it won't vouch for.
	for name, page := range map[string]string{"show": body, "dashboard": dash} {
		if strings.Contains(page, "ZgotmplZ") {
			t.Errorf("an image URL was filtered out by the escaper on the %s page", name)
		}
	}
}

// The dashboard is the one page that can carry a hundred posters at once,
// so they must not all be fetched up front.
func TestDashboardPostersAreLazy(t *testing.T) {
	app, handler := testApp(t)
	seedFullShow(t, app)

	body := get(t, handler, "/?tab=watchlist").Body.String()
	if !strings.Contains(body, `loading="lazy"`) {
		t.Error("dashboard posters are not marked loading=lazy")
	}
	// A background-image is fetched whether or not it is on screen, which
	// is what the img replaced.
	if strings.Contains(body, "background-image") {
		t.Error("a dashboard poster is still a background-image")
	}
}

// A show with no poster still gets the placeholder, not a broken image.
func TestAShowWithNoPosterRendersThePlaceholder(t *testing.T) {
	app, handler := testApp(t)
	if _, err := app.store.InsertShow(ctx(), &FetchedShow{
		TMDBID: 42, Name: "No Art", TMDBStatus: "Ended",
		Seasons: []FetchedSeason{fetchedSeason(1, 1)},
	}); err != nil {
		t.Fatalf("seeding: %v", err)
	}

	body := get(t, handler, "/?tab=watchlist").Body.String()
	if !strings.Contains(body, ">No image<") {
		t.Error("a show with no poster should render the placeholder")
	}
	if strings.Contains(body, `src=""`) {
		t.Error("a show with no poster rendered an empty img src")
	}
}

func TestTheDashboardTabRemembersItselfAndCounts(t *testing.T) {
	app, handler := testApp(t)
	seedFullShow(t, app)

	// The seeded show has nothing watched, so it sits in the watch list -
	// and the default tab is Watching, which is therefore empty.
	rec := get(t, handler, "/")
	if !strings.Contains(rec.Body.String(), "Nothing in Watching yet.") {
		t.Error("the default tab should be Watching, and be empty")
	}
	if !strings.Contains(rec.Body.String(), `href="/?tab=watchlist"`) {
		t.Error("the tabs should link to each category")
	}

	// Choosing a tab is remembered for the next bare visit.
	rec = get(t, handler, "/?tab=watchlist")
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == tabCookie {
			cookie = c
		}
	}
	if cookie == nil || cookie.Value != "watchlist" {
		t.Fatalf("tab cookie = %v", cookie)
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "Game of Thrones") {
		t.Error("the remembered tab should have been reopened")
	}
}

// The next episode is worked out twice: by a query for the dashboard, and from
// the loaded seasons for the show page. The link from one has to land in the
// season the other opens.
func TestTheDashboardLinksToTheNextEpisodeInAnOpenSeason(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)
	detail, _ := app.store.Detail(ctx(), show.ID)
	var next Episode
	for _, season := range detail.Seasons {
		if season.ID == detail.NextSeasonID() {
			next = season.Episodes[0]
		}
	}

	dash := get(t, handler, "/?tab=watchlist").Body.String()
	if want := `href="/show/` + itoa(show.ID) + "#episode-" + itoa(next.ID) + `"`; !strings.Contains(dash, want) {
		t.Errorf("the dashboard does not contain %s", want)
	}

	page := get(t, handler, "/show/"+itoa(show.ID)).Body.String()
	if got := strings.Count(page, "<details open>"); got != 1 {
		t.Errorf("%d seasons are open, want 1", got)
	}
	_, open, _ := strings.Cut(page, "<details open>")
	open, _, _ = strings.Cut(open, "</details>")
	if !strings.Contains(open, `id="episode-`+itoa(next.ID)+`"`) {
		t.Error("the open season does not hold the next episode")
	}
}

// A next episode that has not aired must not read as one to watch tonight.
func TestTheDashboardSaysWhenTheNextEpisodeAirs(t *testing.T) {
	app, handler := testApp(t)
	for i, date := range []string{"2013-04-28", "2999-01-02", ""} {
		season := fetchedSeason(1, 1)
		season.Episodes[0].AirDate = date
		if _, err := app.store.InsertShow(ctx(), &FetchedShow{
			TMDBID: int64(i + 1), Name: "Show", TMDBStatus: "Returning Series",
			Seasons: []FetchedSeason{season},
		}); err != nil {
			t.Fatalf("seeding: %v", err)
		}
	}

	// A line break in the template is only a space on the page.
	body := strings.Join(strings.Fields(get(t, handler, "/?tab=watchlist").Body.String()), " ")
	for _, want := range []string{">28 Apr 2013<", ">Airs 2 Jan 2999<", ">No air date yet<"} {
		if !strings.Contains(body, want) {
			t.Errorf("the dashboard does not contain %q", want)
		}
	}
}

// A tick answers with out-of-band fragments, so one click updates the
// season's progress line and the category badge.
func TestTickingAnEpisodeAnswersWithSwappableFragments(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)
	detail, err := app.store.Detail(ctx(), show.ID)
	if err != nil {
		t.Fatalf("reading detail: %v", err)
	}
	season := detail.Seasons[0]
	episode := season.Episodes[0]

	body := post(t, handler, "/episodes/"+itoa(episode.ID)+"/toggle", true, ticked).Body.String()

	for _, want := range []string{
		`id="season-progress-` + itoa(season.ID) + `"`,
		`id="category-badge"`,
		`hx-swap-oob="true"`,
		"1 / 2 watched",
		"Watching", // the category badge, recomputed
	} {
		if !strings.Contains(body, want) {
			t.Errorf("response does not contain %q\n%s", want, body)
		}
	}

	// Regression: swapping the list replaced the box that was just clicked,
	// which lost a quick second click on it and the keyboard focus.
	if strings.Contains(body, `type="checkbox"`) {
		t.Error("a tick should not replace any checkbox")
	}
	// The other season was not touched, so it is not in the answer.
	if other := detail.Seasons[1]; strings.Contains(body, `id="season-progress-`+itoa(other.ID)+`"`) {
		t.Error("a season the tick did not touch was swapped")
	}
}

// ticked is what a browser sends for a checkbox named "watched" that is
// ticked. One that is not ticked sends nothing.
var ticked = url.Values{"watched": {"on"}}

// Regression: each tick used to flip whatever was stored, so ticking an
// episode on a phone and then on a laptop that still showed it as unwatched
// unwatched it again.
func TestTickingAnEpisodeOnTwoDevicesLeavesItWatched(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)
	detail, err := app.store.Detail(ctx(), show.ID)
	if err != nil {
		t.Fatalf("reading detail: %v", err)
	}
	path := "/episodes/" + itoa(detail.Seasons[0].Episodes[0].ID) + "/toggle"

	// Without its name the checkbox sends nothing, and every tick would
	// arrive as "unwatched".
	page := get(t, handler, "/show/"+itoa(show.ID)).Body.String()
	if !strings.Contains(page, `name="watched"`) {
		t.Error("the checkbox does not send its value")
	}

	for _, step := range []struct {
		name string
		form url.Values
		want string
	}{
		{"phone ticks", ticked, "1 / 2 watched"},
		{"laptop ticks", ticked, "1 / 2 watched"},
		{"phone unticks", nil, "0 / 2 watched"},
		{"laptop unticks", nil, "0 / 2 watched"},
	} {
		body := post(t, handler, path, true, step.form).Body.String()
		if !strings.Contains(body, step.want) {
			t.Errorf("%s: response does not contain %q\n%s", step.name, step.want, body)
		}
	}
}

func TestMarkingASeasonAnswersWithTheWholeSeason(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)
	detail, _ := app.store.Detail(ctx(), show.ID)
	season := detail.Seasons[0]

	body := post(t, handler, "/seasons/"+itoa(season.ID)+"/mark-watched", true, nil).Body.String()

	if !strings.Contains(body, "2 / 2 watched") {
		t.Error("the season's progress should be full")
	}
	if got := strings.Count(body, `id="episodes-`+itoa(season.ID)+`"`); got != 1 {
		t.Errorf("episode list swapped %d times, want 1", got)
	}
}

func TestMarkingAShowSwapsEverySeason(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	body := post(t, handler, "/shows/"+itoa(show.ID)+"/mark-watched", true, nil).Body.String()

	if got := strings.Count(body, `class="episode-list"`); got != 2 {
		t.Errorf("swapped %d episode lists, want 2", got)
	}
	if !strings.Contains(body, "Finished") {
		t.Error("an ended show with everything watched should read as Finished")
	}
}

// Nothing unmarks a season or a show in one go, so one stray tap must not be
// enough to mark it.
func TestMarkingManyEpisodesAsksFirst(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	page := get(t, handler, "/show/"+itoa(show.ID)).Body.String()
	// The show's button, and one for each of its two seasons.
	if got := strings.Count(page, "hx-confirm="); got != 3 {
		t.Errorf("%d buttons ask first, want 3", got)
	}
}

// A POST without htmx's header has to land back on the show page having done
// the same thing. All three routes answer it, though with JavaScript off the
// page sends one only for a season or a show, never for a single episode.
func TestTheSameActionsWorkWithoutHTMX(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)
	detail, _ := app.store.Detail(ctx(), show.ID)
	episode := detail.Seasons[0].Episodes[0]

	rec := post(t, handler, "/episodes/"+itoa(episode.ID)+"/toggle", false, ticked)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusSeeOther)
	}
	if got := rec.Header().Get("Location"); got != "/show/"+itoa(show.ID) {
		t.Errorf("redirected to %q", got)
	}

	detail, err := app.store.Detail(ctx(), show.ID)
	if err != nil {
		t.Fatalf("re-reading detail: %v", err)
	}
	if updated := detail.Seasons[0].Episodes[0]; !updated.Watched {
		t.Errorf("episode watched = %v, want true", updated.Watched)
	}
}

// The text of a database error is for the log. The page gets a plain sentence
// instead, on both ways a mark can be sent.
func TestAFailedMarkDoesNotShowTheDatabaseError(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)
	path := "/shows/" + itoa(show.ID) + "/mark-watched"

	app.store.db.Close()
	_, dbErr := app.store.MarkShow(ctx(), show.ID)
	if dbErr == nil {
		t.Fatal("marking a show should fail with the database closed")
	}

	for _, htmx := range []bool{true, false} {
		rec := post(t, handler, path, htmx, nil)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("htmx %v: status = %d, want %d", htmx, rec.Code, http.StatusInternalServerError)
		}
		if strings.Contains(rec.Body.String(), dbErr.Error()) {
			t.Errorf("htmx %v: the answer shows the database error: %s", htmx, rec.Body)
		}
		// A message in a cookie would turn up on some later page.
		if cookies := rec.Result().Cookies(); len(cookies) > 0 {
			t.Errorf("htmx %v: the answer sets a cookie: %v", htmx, cookies)
		}
	}
}

// A page left open can still show something deleted on another device. Marking
// it must be an error, since that is what makes the page's script reload.
func TestMarkingSomethingThatNoLongerExistsIsNotFound(t *testing.T) {
	_, handler := testApp(t)

	for _, path := range []string{
		"/episodes/999/toggle",
		"/seasons/999/mark-watched",
		"/shows/999/mark-watched",
	} {
		for _, htmx := range []bool{true, false} {
			rec := post(t, handler, path, htmx, ticked)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s, htmx %v: status = %d, want %d", path, htmx, rec.Code, http.StatusNotFound)
			}
		}
	}
}

// Leaving the page right after a click must not undo it.
func TestAMarkIsSavedWhenTheBrowserIsGone(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/shows/"+itoa(show.ID)+"/mark-watched", nil).WithContext(gone)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	detail, err := app.store.Detail(ctx(), show.ID)
	if err != nil {
		t.Fatalf("reading detail: %v", err)
	}
	if detail.Category != Finished {
		t.Errorf("category = %q, want %q", detail.Category, Finished)
	}
}

// The script is all that recovers from a failed mark. Without it, a box stays
// ticked that was never saved.
func TestTheShowPageListensForFailedMarks(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	page := get(t, handler, "/show/"+itoa(show.ID)).Body.String()
	// An error answer, and no answer at all.
	for _, event := range []string{"htmx:responseError", "htmx:sendError"} {
		if !strings.Contains(page, event) {
			t.Errorf("the show page does not listen for %s", event)
		}
	}
}

func TestAddingAShowWithoutAnAPIKeyExplainsItself(t *testing.T) {
	_, handler := testApp(t)

	rec := post(t, handler, "/add", false, url.Values{"tmdb_id": {"1399"}})

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rec.Body.String(), "No TMDB API key set") {
		t.Error("the page should say what is missing")
	}
}

// Each refresh is answered on the page its button is on.
func TestRefreshingWithoutAnAPIKeyExplainsItself(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	for path, page := range map[string]string{
		"/shows/" + itoa(show.ID) + "/refresh": "/show/" + itoa(show.ID),
		"/shows/refresh-all":                   "/settings",
	} {
		rec := post(t, handler, path, false, nil)
		if got := rec.Header().Get("Location"); got != page {
			t.Fatalf("%s: redirected to %q, want %q", path, got, page)
		}
		if !strings.Contains(flashPage(t, handler, rec), "No TMDB API key set.") {
			t.Errorf("%s: the page should say what is missing", path)
		}
	}
}

// A database that fails is not TMDB's doing, and must not pass for an add or a
// refresh that worked. Without the settings table the key cannot be read;
// without the shows table it can, but not what comes next.
func TestAddingAndRefreshingAllReportADatabaseFailure(t *testing.T) {
	for _, path := range []string{"/add", "/shows/refresh-all"} {
		for _, table := range []string{"settings", "shows"} {
			t.Run(path+" without "+table, func(t *testing.T) {
				app, handler := testApp(t)
				if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
					t.Fatalf("setting key: %v", err)
				}
				if _, err := app.store.db.Exec("DROP TABLE " + table); err != nil {
					t.Fatalf("dropping %s: %v", table, err)
				}

				rec := post(t, handler, path, false, url.Values{"tmdb_id": {"1399"}})
				if rec.Code != http.StatusInternalServerError {
					t.Errorf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
				}
			})
		}
	}
}

func TestAddingAnUnparseableIDIsRejectedBeforeTMDB(t *testing.T) {
	app, handler := testApp(t)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	for _, raw := range []string{"", "   ", "0", "abc"} {
		rec := post(t, handler, "/add", false, url.Values{"tmdb_id": {raw}})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status = %d, want %d", raw, rec.Code, http.StatusBadRequest)
		}
		if !strings.Contains(rec.Body.String(), "valid TMDB ID") {
			t.Errorf("%q: the page should ask for a valid id", raw)
		}
	}
}

// ---------- fetching from TMDB ----------

func TestAddingAShowFetchesItAndLandsOnItsPage(t *testing.T) {
	app, handler := testApp(t)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	rec := post(t, handler, "/add", false, url.Values{"tmdb_id": {"1399"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want %d\n%s", rec.Code, http.StatusSeeOther, rec.Body)
	}

	list, err := app.store.ListShows(ctx())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("%d shows tracked, want 1", len(list))
	}
	added := list[0]
	if got := rec.Header().Get("Location"); got != "/show/"+itoa(added.ID) {
		t.Errorf("redirected to %q, want the new show's page", got)
	}
	if added.Name != "Game of Thrones" {
		t.Errorf("name = %q", added.Name)
	}

	// The seasons and episodes came down too. An add that wrote only the
	// show row would still redirect and still flash.
	detail, err := app.store.Detail(ctx(), added.ID)
	if err != nil {
		t.Fatalf("reading detail: %v", err)
	}
	if len(detail.Seasons) != 2 {
		t.Fatalf("%d seasons, want 2", len(detail.Seasons))
	}
	for i, want := range []int{2, 3} {
		if got := len(detail.Seasons[i].Episodes); got != want {
			t.Errorf("season %d has %d episodes, want %d", i+1, got, want)
		}
	}

	if page := flashPage(t, handler, rec); !strings.Contains(page, "Added") {
		t.Error("the show page should confirm the add")
	}
}

// TestAddingAShowSomeoneElseAddedFirstIsAConflictNotACrash covers the gap
// between the tracked check in App.track and its insert. The check happens
// before a TMDB fetch that takes as long as it takes, so two adds of the
// same show can both pass it; until the transaction asked for itself, the
// second one hit the UNIQUE constraint and the user got a 500 for a case
// the add page already has a message for.
func TestAddingAShowSomeoneElseAddedFirstIsAConflictNotACrash(t *testing.T) {
	// Assembled by hand: the fake TMDB needs the store, and the app needs
	// the fake TMDB, so appWithTMDB cannot tie the knot.
	app := &App{store: testStore(t)}
	show := fullShow()
	var raced sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The other add lands while this fetch is in flight - after
		// App.track looked, before it wrote. Holding the fetch open is what
		// makes the race a certainty instead of a coin toss.
		raced.Do(func() {
			if _, err := app.store.InsertShow(ctx(), show); err != nil {
				t.Errorf("inserting behind the fetch: %v", err)
			}
		})
		serveTMDB(w, r, show)
	}))
	t.Cleanup(server.Close)
	app.tmdb = newTMDB(server.Client(), server.URL)
	handler := routes(app, testHost)

	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	rec := post(t, handler, "/add", false, url.Values{"tmdb_id": {"1399"}})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d\n%s", rec.Code, http.StatusConflict, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), alreadyTrackedMsg) {
		t.Errorf("the page should say the show is already tracked:\n%s", rec.Body)
	}

	// The add that lost wrote nothing, so the show the winner stored is
	// still the only one and still whole.
	list, err := app.store.ListShows(ctx())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("%d shows tracked, want 1", len(list))
	}
	detail, err := app.store.Detail(ctx(), list[0].ID)
	if err != nil {
		t.Fatalf("reading detail: %v", err)
	}
	if len(detail.Seasons) != 2 {
		t.Errorf("%d seasons, want 2", len(detail.Seasons))
	}
}

// The comment in App.track claims a failed fetch leaves no trace.
// Nothing checked it, and the cost of it being wrong is a TMDB id that can
// never be added again.
func TestAFailedFetchLeavesNothingTracked(t *testing.T) {
	// One server, down for the first add and healthy for the second: the
	// claim is about the same store accepting the same id afterwards, which
	// two separate servers could not show.
	var down atomic.Bool
	down.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, `{"success":false,"status_code":11}`, http.StatusInternalServerError)
			return
		}
		serveTMDB(w, r, fullShow())
	}))
	t.Cleanup(server.Close)

	app, handler := appWithTMDB(t, server)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	rec := post(t, handler, "/add", false, url.Values{"tmdb_id": {"1399"}})
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if !strings.Contains(rec.Body.String(), "TMDB is having trouble") {
		t.Errorf("the form should explain the upstream failure:\n%s", rec.Body)
	}
	// TMDB's error body belongs in the log, not on the page.
	if strings.Contains(rec.Body.String(), "status_code") {
		t.Error("TMDB's error body reached the page")
	}

	list, err := app.store.ListShows(ctx())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("%d shows tracked after a failed fetch, want 0", len(list))
	}

	// The id is still free. A show row written before the fetch would have
	// consumed it here, and IsTracked would answer 409 forever.
	down.Store(false)
	rec = post(t, handler, "/add", false, url.Values{"tmdb_id": {"1399"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("re-adding: status = %d, want %d\n%s", rec.Code, http.StatusSeeOther, rec.Body)
	}
	if list, err = app.store.ListShows(ctx()); err != nil || len(list) != 1 {
		t.Fatalf("%d shows tracked after the retry, want 1 (err %v)", len(list), err)
	}
}

// The fetch succeeds here and it is the store that refuses the answer, which
// the add page has to report the way it reports a failed fetch.
func TestAddingWhenASeasonComesBackEmptyLeavesNothingTracked(t *testing.T) {
	var empty atomic.Bool
	empty.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		show := fullShow()
		if empty.Load() {
			// Its three episodes are still counted.
			show.Seasons[1].Episodes = nil
		}
		serveTMDB(w, r, show)
	}))
	t.Cleanup(server.Close)

	app, handler := appWithTMDB(t, server)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	rec := post(t, handler, "/add", false, url.Values{"tmdb_id": {"1399"}})
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if !strings.Contains(rec.Body.String(), "TMDB is having trouble right now. Try again in a moment.") {
		t.Errorf("the form should explain the upstream failure:\n%s", rec.Body)
	}
	list, err := app.store.ListShows(ctx())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("%d shows tracked after a refused add, want 0", len(list))
	}

	// The id is still free once TMDB lists the episodes.
	empty.Store(false)
	rec = post(t, handler, "/add", false, url.Values{"tmdb_id": {"1399"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("re-adding: status = %d, want %d\n%s", rec.Code, http.StatusSeeOther, rec.Body)
	}
}

func TestRefreshingAShowPullsNewEpisodes(t *testing.T) {
	// TMDB has gained an episode in season 1 since the show was added.
	upstream := fullShow()
	upstream.Seasons[0] = fetchedSeason(1, 3)

	app, handler := appWithTMDB(t, tmdbServer(t, upstream))
	show := seedFullShow(t, app)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	// Marked before the refresh, so the mark has something to survive.
	detail, err := app.store.Detail(ctx(), show.ID)
	if err != nil {
		t.Fatalf("reading detail: %v", err)
	}
	if _, err := app.store.SetEpisodeWatched(ctx(), detail.Seasons[0].Episodes[0].ID, true); err != nil {
		t.Fatalf("marking: %v", err)
	}

	rec := post(t, handler, "/shows/"+itoa(show.ID)+"/refresh", false, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusSeeOther)
	}
	if got := rec.Header().Get("Location"); got != "/show/"+itoa(show.ID) {
		t.Errorf("redirected to %q", got)
	}
	if page := flashPage(t, handler, rec); !strings.Contains(page, "Metadata refreshed.") {
		t.Error("the show page should confirm the refresh")
	}

	detail, err = app.store.Detail(ctx(), show.ID)
	if err != nil {
		t.Fatalf("re-reading detail: %v", err)
	}
	if got := len(detail.Seasons[0].Episodes); got != 3 {
		t.Fatalf("season 1 has %d episodes after the refresh, want 3", got)
	}
	if !detail.Seasons[0].Episodes[0].Watched {
		t.Error("the watched mark did not survive the refresh")
	}
	if detail.Seasons[0].Episodes[2].Watched {
		t.Error("the new episode arrived already watched")
	}
}

// A season TMDB counts episodes for but returns none of is TMDB contradicting
// itself. Reading that as an empty season would delete every unwatched episode
// in it, and the show could pass for finished, so the refresh has to fail and
// write nothing.
func TestRefreshingWhenASeasonComesBackEmptyChangesNothing(t *testing.T) {
	cases := []struct {
		name      string
		seasonTwo any
	}{
		{"missing page", nil},
		{"no episodes on the page", map[string]any{"episodes": []any{}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := showBody(fullShow())
				body["season/1"] = seasonBody(fullShow().Seasons[0])
				if c.seasonTwo != nil {
					body["season/2"] = c.seasonTwo
				}
				json.NewEncoder(w).Encode(body)
			}))
			t.Cleanup(server.Close)

			app, handler := appWithTMDB(t, server)
			show := seedFullShow(t, app)
			if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
				t.Fatalf("setting key: %v", err)
			}

			rec := post(t, handler, "/shows/"+itoa(show.ID)+"/refresh", false, nil)
			page := flashPage(t, handler, rec)
			if !strings.Contains(page, "TMDB is having trouble right now. Try again in a moment.") {
				t.Error("the show page should explain the upstream failure")
			}
			for _, wrong := range []string{"Metadata refreshed.", "no show with that ID"} {
				if strings.Contains(page, wrong) {
					t.Errorf("the show page says %q", wrong)
				}
			}
			if got := countEpisodes(t, app.store, show.ID); got != 5 {
				t.Errorf("%d episodes after the failed refresh, want all 5", got)
			}
		})
	}
}

// Refreshing looks a show up by id before it talks to TMDB, so an id that is
// not a show is a 404 and not a failed refresh. This is the only test of that
// lookup: it used to be a store method of its own, and folding it into
// Store.Show left the behaviour resting on nothing.
func TestRefreshingAnUnknownShowIsNotFound(t *testing.T) {
	app, handler := testApp(t)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	rec := post(t, handler, "/shows/999/refresh", false, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

// An id that is not a number is refused before anything is looked up. Going on
// from there would refresh show 0, and put a second page under the first.
func TestRefreshingAnUnparseableIDIsNotFound(t *testing.T) {
	app, handler := testApp(t)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	rec := post(t, handler, "/shows/abc/refresh", false, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
	if got := strings.Count(rec.Body.String(), "doesn't exist"); got != 1 {
		t.Errorf("the not-found page came %d times, want 1", got)
	}
}

func TestDeletingAShowRedirectsHomeWithAMessage(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	rec := post(t, handler, "/shows/"+itoa(show.ID)+"/delete", false, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Errorf("status = %d, location = %q", rec.Code, rec.Header().Get("Location"))
	}

	// The message survives the redirect in a cookie and is shown once.
	var flash *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			flash = c
		}
	}
	if flash == nil {
		t.Fatal("no flash cookie was set")
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(flash)
	home := httptest.NewRecorder()
	handler.ServeHTTP(home, req)
	if !strings.Contains(home.Body.String(), "Show deleted.") {
		t.Error("the dashboard should show the message")
	}
	if strings.Contains(home.Body.String(), "Game of Thrones") {
		t.Error("the show should be gone")
	}
}

// There is no login, so the browser's word on where a request came from is
// all that stops another site's page from submitting a form to the app.
func TestAnotherSiteCannotSubmitAForm(t *testing.T) {
	cases := []struct {
		name      string
		fetchSite string
		origin    string
		status    int
	}{
		{"another site", "cross-site", "https://evil.example", http.StatusForbidden},
		// Browsers leave Sec-Fetch-Site out over plain HTTP to anything but
		// localhost, which leaves Origin and Host to compare. httptest
		// requests are for the host example.com.
		{"another site over plain HTTP", "", "http://evil.example", http.StatusForbidden},
		{"the app itself", "same-origin", "https://example.com", http.StatusSeeOther},
		{"the app itself over plain HTTP", "", "http://example.com", http.StatusSeeOther},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app, handler := testApp(t)
			show := seedFullShow(t, app)

			req := httptest.NewRequest(http.MethodPost, "/shows/"+itoa(show.ID)+"/delete", nil)
			req.Header.Set("Origin", c.origin)
			if c.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", c.fetchSite)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != c.status {
				t.Errorf("status = %d, want %d", rec.Code, c.status)
			}

			list, err := app.store.ListShows(ctx())
			if err != nil {
				t.Fatalf("listing: %v", err)
			}
			if kept, want := len(list) == 1, c.status == http.StatusForbidden; kept != want {
				t.Errorf("show still exists = %v, want %v", kept, want)
			}
		})
	}

	// Following a link from another site is not submitting a form.
	_, handler := testApp(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("a link from another site: status = %d, want %d", rec.Code, http.StatusOK)
	}
}

// Regression: another site could show a page in an invisible frame, so that a
// click on that site landed on a button here.
func TestPagesCannotBeFramed(t *testing.T) {
	_, handler := testApp(t)
	if got := get(t, handler, "/").Header().Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
		t.Errorf("Content-Security-Policy = %q", got)
	}
}

// Regression: a site that points its own domain name at this app looks like
// the app itself to the browser, and could download the backup.
func TestOnlyKnownHostNamesAreAnswered(t *testing.T) {
	app, _ := testApp(t)
	for _, c := range []struct {
		allowed string
		host    string
		status  int
	}{
		{"", "localhost:3000", http.StatusOK},
		{"", "127.0.0.1:3000", http.StatusOK},
		{"", "192.168.1.20:3000", http.StatusOK},
		{"", "[::1]:3000", http.StatusOK},
		{"", "evil.example:3000", http.StatusForbidden},
		{"", "localhost.evil.example", http.StatusForbidden},
		{"", "127.0.0.1.evil.example", http.StatusForbidden},
		{"tv.example.com, NAS.local", "tv.example.com", http.StatusOK},
		{"tv.example.com, NAS.local", "nas.local:3000", http.StatusOK},
		{"tv.example.com, NAS.local", "evil.example", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, "/export", nil)
		req.Host = c.host
		rec := httptest.NewRecorder()
		routes(app, c.allowed).ServeHTTP(rec, req)
		if rec.Code != c.status {
			t.Errorf("host %q with %q allowed: status = %d, want %d", c.host, c.allowed, rec.Code, c.status)
		}
	}
}

func TestSettingsShowsAMaskedKeyOnly(t *testing.T) {
	app, handler := testApp(t)
	if err := app.store.SetAPIKey(ctx(), "abcdef1234567890"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	body := get(t, handler, "/settings").Body.String()
	if strings.Contains(body, "abcdef1234567890") {
		t.Error("the settings page must not echo the real key")
	}
	if !strings.Contains(body, "************7890") {
		t.Error("the settings page should show the masked key")
	}
}

// A backup needs no TMDB key, so the link to it must not depend on one.
func TestSettingsLinksToTheBackupWithAndWithoutAKey(t *testing.T) {
	app, handler := testApp(t)
	for _, key := range []string{"", "abcdef1234567890"} {
		if err := app.store.SetAPIKey(ctx(), key); err != nil {
			t.Fatalf("setting key: %v", err)
		}
		if !strings.Contains(get(t, handler, "/settings").Body.String(), `href="/export"`) {
			t.Errorf("with key %q, the settings page does not link to the backup", key)
		}
	}
}

// Settings takes a new key only once TMDB has accepted it. A typo stored over
// a working key would break every add and refresh until someone noticed.
func TestSavingAnAPIKeyStoresOnlyOneTMDBAccepts(t *testing.T) {
	cases := []struct {
		name     string
		key      string
		stored   string
		message  string
		requests int32
	}{
		// Pasting a key tends to bring spaces along.
		{"accepted", "  good-key ", "good-key", "API key saved.", 1},
		{"rejected", "bad-key", "old-key", "TMDB did not accept the API key.", 1},
		{"blank", "", "old-key", "Please enter an API key.", 0},
		{"only spaces", "   ", "old-key", "Please enter an API key.", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tmdb, requests := fakeTMDB(t, 0, -1, 0)
			app := &App{store: testStore(t), tmdb: tmdb}
			handler := routes(app, testHost)
			if err := app.store.SetAPIKey(ctx(), "old-key"); err != nil {
				t.Fatalf("setting key: %v", err)
			}

			rec := post(t, handler, "/settings/apikey", false, url.Values{"api_key": {c.key}})
			if got := rec.Header().Get("Location"); got != "/settings" {
				t.Fatalf("redirected to %q, want /settings", got)
			}
			if page := flashPage(t, handler, rec); !strings.Contains(page, c.message) {
				t.Errorf("settings page does not say %q", c.message)
			}
			if got, err := app.store.APIKey(ctx()); err != nil || got != c.stored {
				t.Errorf("stored key = %q (err %v), want %q", got, err, c.stored)
			}
			if got := atomic.LoadInt32(requests); got != c.requests {
				t.Errorf("made %d requests to TMDB, want %d", got, c.requests)
			}
		})
	}
}

func TestDeletingTheAPIKeyClearsIt(t *testing.T) {
	app, handler := testApp(t)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}

	rec := post(t, handler, "/settings/apikey/delete", false, nil)
	if got := rec.Header().Get("Location"); got != "/settings" {
		t.Fatalf("redirected to %q, want /settings", got)
	}
	if page := flashPage(t, handler, rec); !strings.Contains(page, "API key removed.") {
		t.Error("the settings page should confirm the removal")
	}
	if got, err := app.store.APIKey(ctx()); err != nil || got != "" {
		t.Errorf("stored key = %q (err %v), want none", got, err)
	}
}

func TestTheBackupDownloadIsARealDatabase(t *testing.T) {
	app, handler := testApp(t)
	show := seedFullShow(t, app)

	rec := get(t, handler, "/export")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment;") {
		t.Errorf("content-disposition = %q", rec.Header().Get("Content-Disposition"))
	}
	// Opened the way a restored backup is, and holding what was saved.
	path := filepath.Join(t.TempDir(), "gotime.db")
	if err := os.WriteFile(path, rec.Body.Bytes(), 0o600); err != nil {
		t.Fatalf("saving the backup: %v", err)
	}
	db, err := openDB(path)
	if err != nil {
		t.Fatalf("opening the backup: %v", err)
	}
	defer db.Close()
	if got := countEpisodes(t, NewStore(db), show.ID); got != 5 {
		t.Errorf("the backup holds %d episodes of the show, want 5", got)
	}
}

func TestStaticAssetsAreServedFromTheBinary(t *testing.T) {
	_, handler := testApp(t)

	for _, path := range []string{"/static/style.css", "/static/htmx.min.js", "/static/archivo.woff2", "/static/archivo-ext.woff2"} {
		rec := get(t, handler, path)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d", path, rec.Code)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("%s: empty", path)
		}
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestRefreshAllCountsEveryShow covers refresh-all now that it works on
// several shows at once: the counters are written from many goroutines, and
// a show that fails must not be counted as refreshed. Run with -race, this
// is also the check that the shared state is guarded.
func TestRefreshAllCountsEveryShow(t *testing.T) {
	const (
		shows       = 12
		failingName = "/tv/5"
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// One show is missing from TMDB; the rest answer normally.
		if strings.HasPrefix(r.URL.Path, failingName) {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"success":false,"status_code":34}`))
			return
		}
		w.Write([]byte(`{"id":1,"name":"Refreshed","status":"Ended",
			"seasons":[{"season_number":1,"name":"Season 1","episode_count":1}],
			"season/1":{"episodes":[{"episode_number":1,"name":"Pilot","air_date":"2011-04-17"}]}}`))
	}))
	t.Cleanup(server.Close)

	app := &App{store: testStore(t), tmdb: newTMDB(server.Client(), server.URL)}
	handler := routes(app, testHost)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}
	for i := range shows {
		if _, err := app.store.InsertShow(ctx(), &FetchedShow{
			TMDBID: int64(i), Name: "Show " + itoa(int64(i)), TMDBStatus: "Ended",
			Seasons: []FetchedSeason{fetchedSeason(1, 1)},
		}); err != nil {
			t.Fatalf("seeding show %d: %v", i, err)
		}
	}

	rec := post(t, handler, "/shows/refresh-all", false, nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d", rec.Code)
	}

	var flash *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			flash = c
		}
	}
	if flash == nil {
		t.Fatal("no flash cookie was set")
	}
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.AddCookie(flash)
	page := httptest.NewRecorder()
	handler.ServeHTTP(page, req)

	want := "Refreshed 11 shows. 1 failed."
	if !strings.Contains(page.Body.String(), want) {
		t.Errorf("settings page does not report %q", want)
	}
	// The failure was a 404 from TMDB; its JSON stays in the log.
	if strings.Contains(page.Body.String(), "status_code") {
		t.Error("TMDB's error body reached the page")
	}

	// Every show that succeeded actually has the new metadata.
	list, err := app.store.ListShows(ctx())
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	var renamed int
	for _, s := range list {
		if s.Name == "Refreshed" {
			renamed++
		}
	}
	if renamed != shows-1 {
		t.Errorf("%d shows were updated, want %d", renamed, shows-1)
	}
}

// TestRefreshAllStopsWhenTheClientGoesAway covers the path the counting
// test cannot reach. Refresh-all hands out work only while someone is
// waiting for the answer, so a cancelled run stops starting shows - and the
// shows it never started are not successes. Nothing else asserts that
// distinction: an unstarted show has no error recorded against it, which
// reads as "fine" unless the count knows how far the run actually got.
func TestRefreshAllStopsWhenTheClientGoesAway(t *testing.T) {
	const shows = 12

	// Every refresh is held open, so the run cannot finish on its own and
	// the only way out is the cancellation this test is about.
	release := make(chan struct{})
	defer close(release)
	var started atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started.Add(1)
		<-release
	}))
	t.Cleanup(server.Close)

	app := &App{store: testStore(t), tmdb: newTMDB(server.Client(), server.URL)}
	handler := routes(app, testHost)
	if err := app.store.SetAPIKey(ctx(), "key"); err != nil {
		t.Fatalf("setting key: %v", err)
	}
	for i := range shows {
		if _, err := app.store.InsertShow(ctx(), &FetchedShow{
			TMDBID: int64(i), Name: "Show " + itoa(int64(i)), TMDBStatus: "Ended",
			Seasons: []FetchedSeason{fetchedSeason(1, 1)},
		}); err != nil {
			t.Fatalf("seeding show %d: %v", i, err)
		}
	}

	// Built by hand rather than with post: this is the one request whose
	// context the test has to hold on to.
	reqCtx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/shows/refresh-all", nil).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(rec, req)
	}()

	// Wait until every slot is busy. The loop is then parked handing out
	// the next one, which is exactly where cancellation has to be noticed.
	deadline := time.Now().Add(10 * time.Second)
	for started.Load() < refreshConcurrency {
		if time.Now().After(deadline) {
			t.Fatalf("%d refreshes started, want %d", started.Load(), refreshConcurrency)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("refresh-all did not return after the client went away")
	}

	// The shows that were running were all cut off mid-request, so none of
	// them succeeded. The rest were never begun, and must not be reported
	// as refreshed.
	want := fmt.Sprintf("Refreshed 0 shows. %d failed.", refreshConcurrency)
	if page := flashPage(t, handler, rec); !strings.Contains(page, want) {
		t.Errorf("settings page does not report %q", want)
	}
}
