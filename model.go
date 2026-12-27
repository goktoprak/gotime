package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Category is which shelf a Show currently sits on. Always derived from
// watched progress and the show's production status, never chosen by the
// user, and only ever computed on the server.
//
// The values are the strings stored in the `category` column, and they
// double as the CSS modifier on `.tab-btn` and the ?tab= query value.
type Category string

const (
	Watchlist Category = "watchlist"
	Watching  Category = "watching"
	Ongoing   Category = "ongoing"
	Finished  Category = "finished"
)

// AllCategories lists every category, in the order the dashboard shows its
// tabs.
var AllCategories = []Category{Watching, Ongoing, Watchlist, Finished}

// Label is how the category is written in the UI.
func (c Category) Label() string {
	switch c {
	case Watchlist:
		return "Watch List"
	case Watching:
		return "Watching"
	case Ongoing:
		return "Ongoing"
	case Finished:
		return "Finished"
	}
	return string(c)
}

// ParseCategory reads the stored form back. Anything else - a hand-edited
// database, a mangled URL, a stale cookie - is not a category.
func ParseCategory(s string) (Category, bool) {
	for _, c := range AllCategories {
		if string(c) == s {
			return c, true
		}
	}
	return "", false
}

// Show is one tracked TV series, mirroring the `shows` table.
type Show struct {
	ID       int64
	TMDBID   int64
	Name     string
	Overview string
	// PosterPath and BackdropPath are TMDB's bare path fragments; the size
	// segment is chosen per use site by PosterURL / BackdropURL.
	PosterPath   string
	BackdropPath string
	// TMDBStatus is TMDB's own production status: "Returning Series",
	// "Ended", and so on. Mirrored verbatim; only interpreted to split
	// Ongoing from Finished.
	TMDBStatus      string
	Category        Category
	AddedAt         string
	LastRefreshedAt string
}

// Season is one numbered run of episodes, mirroring the `seasons` table.
type Season struct {
	ID           int64
	ShowID       int64
	SeasonNumber int64
	Name         string
	EpisodeCount int64
}

// Episode mirrors the `episodes` table. Watched is the only fact in the
// system the user authors directly.
type Episode struct {
	ID            int64
	SeasonID      int64
	EpisodeNumber int64
	Name          string
	AirDate       string
	Watched       bool
	WatchedAt     string
}

// SeasonDetail is a season together with its episodes, as the show page
// renders it.
type SeasonDetail struct {
	Season
	Episodes []Episode
}

// ShowDetail is everything the show page needs in one value.
type ShowDetail struct {
	Show
	Seasons []SeasonDetail
}

// NextSeasonID is the season holding the next unwatched episode, or 0 when
// there is none. Specials are passed over, as they are for the category.
func (d ShowDetail) NextSeasonID() int64 {
	for _, season := range d.Seasons {
		if season.SeasonNumber != 0 && season.WatchedCount() < season.TotalCount() {
			return season.ID
		}
	}
	return 0
}

// Progress is how far along a show is, as its dashboard entry reads it.
// Specials are left out, as they are for the category.
type Progress struct {
	Watched, Total int
	// Next is the first unwatched episode, and nil when there is none.
	Next *NextEpisode
}

type NextEpisode struct {
	Episode
	SeasonNumber int64
}

// WatchUpdate is what a watch mutation reports back: the Show, whose
// Category the mutation may have moved, and the Seasons it touched.
//
// The Season is the unit. Ticking one Episode reports its whole Season
// rather than the single row, so the three watch actions differ only in how
// many Seasons they carry and one render path serves all of them.
//
// Show is a named field rather than embedded, unlike ShowDetail: the two
// look alike but mean different things, and Seasons here is what changed,
// not what exists.
type WatchUpdate struct {
	Show    Show
	Seasons []SeasonDetail
}

// DisplayName falls back to the season number: TMDB doesn't always name a
// season.
func (s SeasonDetail) DisplayName() string {
	if s.Name != "" {
		return s.Name
	}
	return "Season " + strconv.FormatInt(s.SeasonNumber, 10)
}

// WatchedCount and TotalCount are the season's progress, as the season
// header reads it: "3 / 10 watched".
func (s SeasonDetail) WatchedCount() int {
	watched := 0
	for _, e := range s.Episodes {
		if e.Watched {
			watched++
		}
	}
	return watched
}

func (s SeasonDetail) TotalCount() int { return len(s.Episodes) }

// DisplayName gives an untitled episode something to render.
func (e Episode) DisplayName() string {
	if e.Name != "" {
		return e.Name
	}
	return "Untitled"
}

// tmdbStatusIsAiring maps a raw TMDB show status into whether the show is
// still actively producing new content ("airing") or is done. An unknown or
// missing status is not airing: a show can only be Ongoing on a positive
// signal.
func tmdbStatusIsAiring(tmdbStatus string) bool {
	switch tmdbStatus {
	case "Returning Series", "In Production", "Planned", "Pilot":
		return true
	}
	return false
}

// deriveCategory applies the category rules to one loaded show.
//
//   - no episodes stored -> the category it already has
//   - no episodes watched yet -> Watchlist
//   - some episodes watched, but not all -> Watching
//   - all episodes watched:
//   - TMDB production status still airing/upcoming -> Ongoing
//   - TMDB production status ended/canceled        -> Finished
//
// No episode data at all is not a category. A refresh that hasn't filled the
// seasons in yet must leave the show where it was.
//
// An episode that has not aired counts like any other, so a show in the middle
// of a season stays in Watching. A show previously Ongoing or Finished that
// gains new unwatched episodes (a new season dropped) falls back to Watching on
// its own, since the rules above already produce that result.
//
// Specials (season 0) are excluded from the counts entirely. TMDB files a
// large and unstable set of shorts, recaps and clips under season 0, so
// counting them would hold shows in Watching indefinitely and reclassify
// them whenever TMDB adds one. They are still stored, shown and
// individually markable - they just don't decide the category.
func deriveCategory(show ShowDetail) Category {
	var total, watched int
	for _, season := range show.Seasons {
		if season.SeasonNumber != 0 {
			total += season.TotalCount()
			watched += season.WatchedCount()
		}
	}

	switch {
	case total == 0:
		return show.Category
	case watched == 0:
		return Watchlist
	case watched < total:
		return Watching
	case tmdbStatusIsAiring(show.TMDBStatus):
		return Ongoing
	default:
		return Finished
	}
}

// hasAired reports whether an episode can have been watched as of today, a date
// in the form TMDB writes them, which compares as text. A season or show mark
// passes over the episodes that have not aired: marked early, they would never
// show up as unwatched.
//
// An episode with no date is one still to come while the show is airing, and
// otherwise an old one TMDB has no date for.
func hasAired(show Show, episode Episode, today string) bool {
	if episode.AirDate == "" {
		return !tmdbStatusIsAiring(show.TMDBStatus)
	}
	return episode.AirDate <= today
}

// reconcile decides how far to believe a fetched show, given the seasons
// stored for it. It returns the ids of the episodes and seasons to remove, or
// an error if the answer must not be stored at all.
//
//   - a season that counts episodes but lists none -> the answer is refused
//   - no seasons at all                            -> nothing is removed
//   - an episode TMDB no longer lists              -> removed, unless watched
//   - a season TMDB no longer lists                -> removed, unless one of
//     its episodes is watched
//
// A watched episode stays because its mark could not be got back, and TMDB can
// drop a season and restore it later. It cannot hold the show back, since it
// counts as watched too. An unwatched one would, forever, so that one goes.
// Unticking a kept episode and refreshing again removes it.
//
// Specials (season 0) follow the same rules as any other season: they are
// excluded from the category, not from the data.
//
// Nothing else judges an answer: the client passes on what TMDB said, and
// writeSeasons applies what this returns. A new show is judged the same way and
// simply has nothing stored.
func reconcile(stored []SeasonDetail, fetched *FetchedShow) (removeEpisodes, removeSeasons []int64, err error) {
	// No seasons at all reads as a bad answer, not as an instruction to empty
	// the show. Nothing here can tell one from the other, so the reading that
	// keeps data wins.
	if len(fetched.Seasons) == 0 {
		return nil, nil, nil
	}

	// Season number -> the episode numbers TMDB lists in it.
	reported := map[int64]map[int64]bool{}
	for _, season := range fetched.Seasons {
		// No episodes and a count of zero is a real state: announced but
		// unaired. With a count it is TMDB contradicting itself, and believing
		// it would remove every unwatched episode in there.
		if season.EpisodeCount > 0 && len(season.Episodes) == 0 {
			return nil, nil, fmt.Errorf("season %d: %w", season.Number, errSeasonEmpty)
		}
		reported[season.Number] = map[int64]bool{}
		for _, episode := range season.Episodes {
			reported[season.Number][episode.Number] = true
		}
	}

	for _, season := range stored {
		episodes, listed := reported[season.SeasonNumber]
		for _, episode := range season.Episodes {
			if !episode.Watched && !episodes[episode.EpisodeNumber] {
				removeEpisodes = append(removeEpisodes, episode.ID)
			}
		}
		if !listed && season.WatchedCount() == 0 {
			removeSeasons = append(removeSeasons, season.ID)
		}
	}
	return removeEpisodes, removeSeasons, nil
}

// maskAPIKey builds the display version of an API key: all but the last four
// characters replaced with asterisks. Very short keys (<= 4 characters,
// which shouldn't happen with a real TMDB key) are masked entirely.
//
// Counts runes, not bytes, so a multi-byte key isn't sliced mid-character.
func maskAPIKey(key string) string {
	runes := []rune(key)
	if len(runes) <= 4 {
		return strings.Repeat("*", len(runes))
	}
	return strings.Repeat("*", len(runes)-4) + string(runes[len(runes)-4:])
}

// formatDate writes a TMDB date the way people do: "2013-04-28" becomes
// "28 Apr 2013". Anything else is shown as it came.
func formatDate(date string) string {
	t, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return date
	}
	return t.Format("2 Jan 2006")
}

// posterURL and backdropURL build TMDB image URLs from the bare path
// fragments TMDB returns. Empty means the show has no image, and the
// templates render a placeholder instead.
func posterURL(path string) string {
	if path == "" {
		return ""
	}
	return "https://image.tmdb.org/t/p/w500" + path
}

func backdropURL(path string) string {
	if path == "" {
		return ""
	}
	return "https://image.tmdb.org/t/p/w780" + path
}
