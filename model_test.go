package main

import (
	"errors"
	"slices"
	"testing"
)

func TestMaskingKeepsOnlyTheLastFourCharacters(t *testing.T) {
	if got := maskAPIKey("abcdef1234567890"); got != "************7890" {
		t.Errorf("mask = %q", got)
	}
}

func TestMaskingHidesEverythingForShortKeys(t *testing.T) {
	for key, want := range map[string]string{"": "", "a": "*", "abcd": "****"} {
		if got := maskAPIKey(key); got != want {
			t.Errorf("mask(%q) = %q, want %q", key, got, want)
		}
	}
}

// The masking arithmetic counts runes, not bytes: a multi-byte key must not
// be sliced mid-character.
func TestMaskingCountsRunesNotBytes(t *testing.T) {
	for key, want := range map[string]string{
		"áéíóúab": "***óúab",
		"🔑🔑🔑🔑🔑":   "*🔑🔑🔑🔑",
		// Exactly four characters but sixteen bytes - masked entirely.
		"🔑🔑🔑🔑": "****",
	} {
		if got := maskAPIKey(key); got != want {
			t.Errorf("mask(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestAiringStatusesAreRecognised(t *testing.T) {
	for _, status := range []string{"Returning Series", "In Production", "Planned", "Pilot"} {
		if !tmdbStatusIsAiring(status) {
			t.Errorf("%q should count as airing", status)
		}
	}
}

func TestFinishedAndUnknownStatusesAreNotAiring(t *testing.T) {
	for _, status := range []string{"Ended", "Canceled", "Cancelled", "", "returning series"} {
		if tmdbStatusIsAiring(status) {
			t.Errorf("%q should not count as airing", status)
		}
	}
}

// The whole category rule, on plain values. That every change to a show saves
// the answer is for the store tests.
func TestDeriveCategory(t *testing.T) {
	// season has the first `watched` of its episodes watched.
	season := func(number int64, episodes, watched int) SeasonDetail {
		s := SeasonDetail{Season: Season{SeasonNumber: number}}
		for i := range episodes {
			s.Episodes = append(s.Episodes, Episode{Watched: i < watched})
		}
		return s
	}
	unaired := SeasonDetail{Season: Season{SeasonNumber: 2}, Episodes: []Episode{{AirDate: "2999-01-01"}}}

	cases := []struct {
		name       string
		before     Category
		tmdbStatus string
		seasons    []SeasonDetail
		want       Category
	}{
		{"nothing watched is the watch list", Watching, "Ended",
			[]SeasonDetail{season(1, 5, 0)}, Watchlist},
		{"nothing watched while still airing is the watch list", Watching, "Returning Series",
			[]SeasonDetail{season(1, 3, 0)}, Watchlist},
		{"part way through is watching", Watchlist, "Ended",
			[]SeasonDetail{season(1, 5, 2)}, Watching},
		{"part way through while still airing is watching", Watchlist, "Returning Series",
			[]SeasonDetail{season(1, 3, 1)}, Watching},
		{"all watched and still airing is ongoing", Watching, "Returning Series",
			[]SeasonDetail{season(1, 5, 5)}, Ongoing},
		{"all watched and ended is finished", Watching, "Ended",
			[]SeasonDetail{season(1, 5, 5)}, Finished},
		{"all watched with no status is finished", Watching, "",
			[]SeasonDetail{season(1, 5, 5)}, Finished},
		{"a new episode reopens a finished show", Finished, "Ended",
			[]SeasonDetail{season(1, 6, 5)}, Watching},
		{"a new episode reopens an ongoing show", Ongoing, "Returning Series",
			[]SeasonDetail{season(1, 3, 2)}, Watching},
		{"every season counts", Finished, "Ended",
			[]SeasonDetail{season(1, 2, 2), season(2, 2, 0)}, Watching},
		{"an episode that has not aired counts", Ongoing, "Returning Series",
			[]SeasonDetail{season(1, 2, 2), unaired}, Watching},

		{"unwatched specials do not hold a show back", Watching, "Ended",
			[]SeasonDetail{season(0, 5, 0), season(1, 2, 2)}, Finished},
		{"watching only specials does not start a show", Watchlist, "Ended",
			[]SeasonDetail{season(0, 3, 3), season(1, 2, 0)}, Watchlist},

		// Missing data must not reclassify a show.
		{"no seasons leaves the category alone", Finished, "Ended",
			nil, Finished},
		{"a season with no episodes yet leaves the category alone", Ongoing, "Returning Series",
			[]SeasonDetail{season(1, 0, 0)}, Ongoing},
		{"nothing but specials leaves the category alone", Watching, "Ended",
			[]SeasonDetail{season(0, 3, 3)}, Watching},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := deriveCategory(ShowDetail{
				Show:    Show{Category: c.before, TMDBStatus: c.tmdbStatus},
				Seasons: c.seasons,
			})
			if got != c.want {
				t.Errorf("category = %q, want %q", got, c.want)
			}
		})
	}
}

func TestHasAired(t *testing.T) {
	const today = "2024-06-15"
	cases := []struct {
		name, airDate string
		airing, ended bool
	}{
		{"the day before", "2024-06-14", true, true},
		{"the same day", "2024-06-15", true, true},
		{"the day after", "2024-06-16", false, false},
		// Still to come while the show runs, and an old one once it has ended.
		{"no date", "", false, true},
	}
	for _, c := range cases {
		for status, want := range map[string]bool{"Returning Series": c.airing, "Ended": c.ended} {
			t.Run(c.name+" "+status, func(t *testing.T) {
				got := hasAired(Show{TMDBStatus: status}, Episode{AirDate: c.airDate}, today)
				if got != want {
					t.Errorf("aired = %v, want %v", got, want)
				}
			})
		}
	}
}

// Which stored rows a refresh may remove, on plain values. That the store then
// removes those and no others is for the store tests.
func TestReconcile(t *testing.T) {
	// The specials and season 1 have one episode watched and one not. Nothing
	// in season 2 is watched.
	stored := []SeasonDetail{
		{Season: Season{ID: 10, SeasonNumber: 0}, Episodes: []Episode{
			{ID: 11, EpisodeNumber: 1, Watched: true}, {ID: 12, EpisodeNumber: 2}}},
		{Season: Season{ID: 20, SeasonNumber: 1}, Episodes: []Episode{
			{ID: 21, EpisodeNumber: 1, Watched: true}, {ID: 22, EpisodeNumber: 2}}},
		{Season: Season{ID: 30, SeasonNumber: 2}, Episodes: []Episode{
			{ID: 31, EpisodeNumber: 1}, {ID: 32, EpisodeNumber: 2}}},
	}
	specials, first, second := fetchedSeason(0, 2), fetchedSeason(1, 2), fetchedSeason(2, 2)
	countedButEmpty := FetchedSeason{Number: 2, EpisodeCount: 2}

	cases := []struct {
		name           string
		stored         []SeasonDetail
		fetched        *FetchedShow
		removeEpisodes []int64
		removeSeasons  []int64
		err            error
	}{
		{"everything still listed removes nothing", stored,
			fetched("Ended", specials, first, second), nil, nil, nil},
		{"a season counted but empty is refused", stored,
			fetched("Ended", specials, first, countedButEmpty), nil, nil, errSeasonEmpty},
		{"a new show is refused for it too", nil,
			fetched("Ended", first, countedButEmpty), nil, nil, errSeasonEmpty},
		{"no seasons at all removes nothing", stored,
			fetched("Ended"), nil, nil, nil},
		{"a new show may have no seasons", nil,
			fetched("Ended"), nil, nil, nil},
		{"a season listed with no episodes yet keeps only the watched ones", stored,
			fetched("Ended", specials, fetchedSeason(1, 0), second), []int64{22}, nil, nil},
		{"a dropped season goes", stored,
			fetched("Ended", specials, first), []int64{31, 32}, []int64{30}, nil},
		{"a dropped season with a watched episode stays for it", stored,
			fetched("Ended", specials, second), []int64{22}, nil, nil},
		{"a dropped episode goes", stored,
			fetched("Ended", specials, numberedSeason(1, 1), second), []int64{22}, nil, nil},
		{"a dropped episode that is watched stays", stored,
			fetched("Ended", specials, numberedSeason(1, 2), second), nil, nil, nil},
		{"specials follow the same rules", stored,
			fetched("Ended", first, second), []int64{12}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			removeEpisodes, removeSeasons, err := reconcile(c.stored, c.fetched)
			if !errors.Is(err, c.err) {
				t.Errorf("err = %v, want %v", err, c.err)
			}
			if !slices.Equal(removeEpisodes, c.removeEpisodes) {
				t.Errorf("removes episodes %v, want %v", removeEpisodes, c.removeEpisodes)
			}
			if !slices.Equal(removeSeasons, c.removeSeasons) {
				t.Errorf("removes seasons %v, want %v", removeSeasons, c.removeSeasons)
			}
		})
	}
}

// The stored form is load-bearing in three places: the database column, the
// ?tab= query parameter, and the CSS class on the badge.
func TestCategoriesKeepTheirStoredSpelling(t *testing.T) {
	want := []string{"watching", "ongoing", "watchlist", "finished"}
	for i, category := range AllCategories {
		if string(category) != want[i] {
			t.Errorf("tab %d is %q, want %q", i, category, want[i])
		}
	}
}

func TestEveryCategoryRoundTripsThroughItsStoredForm(t *testing.T) {
	for _, category := range AllCategories {
		got, ok := ParseCategory(string(category))
		if !ok || got != category {
			t.Errorf("parse(%q) = %q, %v", category, got, ok)
		}
	}
}

func TestAnUnrecognisedCategoryDoesNotParse(t *testing.T) {
	for _, s := range []string{"", "Watching", "abandoned"} {
		if _, ok := ParseCategory(s); ok {
			t.Errorf("%q should not parse as a category", s)
		}
	}
}

func TestSeasonAndEpisodeFallBackToSomethingRenderable(t *testing.T) {
	unnamed := SeasonDetail{Season: Season{SeasonNumber: 2}}
	if got := unnamed.DisplayName(); got != "Season 2" {
		t.Errorf("season name = %q, want %q", got, "Season 2")
	}
	named := SeasonDetail{Season: Season{SeasonNumber: 2, Name: "The Second"}}
	if got := named.DisplayName(); got != "The Second" {
		t.Errorf("season name = %q", got)
	}
	if got := (Episode{}).DisplayName(); got != "Untitled" {
		t.Errorf("episode name = %q, want %q", got, "Untitled")
	}
}

func TestImageURLsAreEmptyWhenTMDBHasNoImage(t *testing.T) {
	if got := posterURL(""); got != "" {
		t.Errorf("poster = %q, want empty", got)
	}
	if got := posterURL("/abc.jpg"); got != "https://image.tmdb.org/t/p/w500/abc.jpg" {
		t.Errorf("poster = %q", got)
	}
	if got := backdropURL("/abc.jpg"); got != "https://image.tmdb.org/t/p/w780/abc.jpg" {
		t.Errorf("backdrop = %q", got)
	}
}
