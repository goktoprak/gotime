package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// Everything that reads or writes tracked shows, seasons, episodes and
// categories. Nothing here calls TMDB: tracking.go fetches first and hands
// the result in, which is what makes every operation testable against a
// throwaway database file.
type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// errNotFound is a missing row. The HTTP layer turns it into a 404.
var errNotFound = errors.New("not found")

// errAlreadyTracked is a second add of a show that is already tracked.
// InsertShow returns it from inside its own transaction, which is the only
// place the answer cannot go stale before the insert lands.
var errAlreadyTracked = errors.New("show already tracked")

const showColumns = `id, tmdb_id, name, overview, poster_path, backdrop_path,
	tmdb_status, category, added_at, last_refreshed_at`

// now is the timestamp format both apps write: RFC 3339 in UTC.
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// today is the date hasAired compares with, in the form TMDB writes dates.
func today() string { return time.Now().UTC().Format(time.DateOnly) }

// ---------- settings ----------

// APIKey returns the stored TMDB key, or "" if none is set. A key stored as
// the empty string reads as absent.
func (s *Store) APIKey(ctx context.Context) (string, error) {
	var key sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT tmdb_api_key FROM settings WHERE id = 1`).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		// The settings row is seeded at migration time, so this only
		// happens if it was deleted by hand.
		return "", nil
	}
	return key.String, err
}

func (s *Store) SetAPIKey(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE settings SET tmdb_api_key = ? WHERE id = 1`, key)
	return err
}

func (s *Store) ClearAPIKey(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE settings SET tmdb_api_key = NULL WHERE id = 1`)
	return err
}

// Snapshot writes a consistent copy of the whole database to path via
// `VACUUM INTO`, which is safe even with uncheckpointed WAL writes
// outstanding.
func (s *Store) Snapshot(ctx context.Context, path string) error {
	_, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}

// ---------- reading shows ----------

// queryer is the read half that *sql.DB and *sql.Tx have in common, so a
// read can run either on the pool or inside a transaction that has not
// committed yet. Two methods, not three: reads do not exec, and admitting
// ExecContext here would blur which of these functions can mutate.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) ListShows(ctx context.Context) ([]Show, error) {
	return loadShows(ctx, s.db)
}

// The load* functions are the reads themselves; the Store methods beside
// them are call sites that pass the pool, or for Detail, which is several
// queries, a transaction. A mutation that has to end with a read passes its
// own transaction instead, so what it returns is the row it just wrote
// rather than whatever the pool sees a moment later.
func loadShows(ctx context.Context, q queryer) ([]Show, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+showColumns+` FROM shows ORDER BY name COLLATE NOCASE ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var shows []Show
	for rows.Next() {
		show, err := scanShow(rows)
		if err != nil {
			return nil, err
		}
		shows = append(shows, show)
	}
	return shows, rows.Err()
}

// Progress is how far along every show of a category is, by show id. A show
// with no episodes outside its specials is not in the map.
func (s *Store) Progress(ctx context.Context, category Category) (map[int64]Progress, error) {
	// Sorted by watched first, a show's top row is its next episode, or a
	// watched one if none is left.
	rows, err := s.db.QueryContext(ctx,
		`SELECT show_id, seen, total, tmdb_season_number,
		        id, season_id, tmdb_episode_number, name, air_date, watched
		 FROM (
		     SELECT s.show_id, s.tmdb_season_number, e.*,
		            SUM(e.watched) OVER (PARTITION BY s.show_id) AS seen,
		            COUNT(*) OVER (PARTITION BY s.show_id) AS total,
		            ROW_NUMBER() OVER (PARTITION BY s.show_id
		                ORDER BY e.watched, s.tmdb_season_number, e.tmdb_episode_number) AS place
		     FROM episodes e
		     JOIN seasons s ON e.season_id = s.id
		     JOIN shows sh ON s.show_id = sh.id
		     WHERE sh.category = ? AND s.tmdb_season_number <> 0
		 )
		 WHERE place = 1`, string(category))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	progress := map[int64]Progress{}
	for rows.Next() {
		var (
			showID        int64
			p             Progress
			next          NextEpisode
			name, airDate sql.NullString
		)
		if err := rows.Scan(&showID, &p.Watched, &p.Total, &next.SeasonNumber,
			&next.ID, &next.SeasonID, &next.EpisodeNumber, &name, &airDate, &next.Watched); err != nil {
			return nil, err
		}
		if !next.Watched {
			next.Name, next.AirDate = name.String, airDate.String
			p.Next = &next
		}
		progress[showID] = p
	}
	return progress, rows.Err()
}

// Show loads one show row. Every operation that returns a show goes through
// loadShow, so a missing show behaves identically across all of them.
func (s *Store) Show(ctx context.Context, showID int64) (Show, error) {
	return loadShow(ctx, s.db, showID)
}

func loadShow(ctx context.Context, q queryer, showID int64) (Show, error) {
	row := q.QueryRowContext(ctx,
		`SELECT `+showColumns+` FROM shows WHERE id = ?`, showID)
	show, err := scanShow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Show{}, errNotFound
	}
	return show, err
}

// Detail loads the whole show in two queries - one for seasons, one for
// every episode under it - and groups them in memory. They share a
// transaction because a refresh committing between them would return
// episodes of a season the first query never saw.
func (s *Store) Detail(ctx context.Context, showID int64) (ShowDetail, error) {
	var detail ShowDetail
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		detail, err = loadDetail(ctx, tx, showID)
		return err
	})
	if err != nil {
		return ShowDetail{}, err
	}
	return detail, nil
}

func loadDetail(ctx context.Context, q queryer, showID int64) (ShowDetail, error) {
	show, err := loadShow(ctx, q, showID)
	if err != nil {
		return ShowDetail{}, err
	}

	seasonRows, err := q.QueryContext(ctx,
		`SELECT id, show_id, tmdb_season_number, name, episode_count
		 FROM seasons WHERE show_id = ? ORDER BY tmdb_season_number ASC`, showID)
	if err != nil {
		return ShowDetail{}, err
	}
	defer seasonRows.Close()

	detail := ShowDetail{Show: show}
	// season id -> position in detail.Seasons, so episodes can be filed in
	// one pass instead of rescanning the slice per episode. The episode
	// query below joins through seasons on the same show_id, so it returns
	// exactly the seasons this map was built from and every lookup hits.
	at := map[int64]int{}
	for seasonRows.Next() {
		var (
			season Season
			name   sql.NullString
		)
		if err := seasonRows.Scan(&season.ID, &season.ShowID, &season.SeasonNumber,
			&name, &season.EpisodeCount); err != nil {
			return ShowDetail{}, err
		}
		season.Name = name.String
		at[season.ID] = len(detail.Seasons)
		detail.Seasons = append(detail.Seasons, SeasonDetail{Season: season})
	}
	if err := seasonRows.Err(); err != nil {
		return ShowDetail{}, err
	}

	episodeRows, err := q.QueryContext(ctx,
		`SELECT e.id, e.season_id, e.tmdb_episode_number, e.name, e.air_date,
		        e.watched, e.watched_at
		 FROM episodes e
		 JOIN seasons s ON e.season_id = s.id
		 WHERE s.show_id = ?
		 ORDER BY s.tmdb_season_number ASC, e.tmdb_episode_number ASC`, showID)
	if err != nil {
		return ShowDetail{}, err
	}
	defer episodeRows.Close()

	for episodeRows.Next() {
		episode, err := scanEpisode(episodeRows)
		if err != nil {
			return ShowDetail{}, err
		}
		i := at[episode.SeasonID]
		detail.Seasons[i].Episodes = append(detail.Seasons[i].Episodes, episode)
	}
	return detail, episodeRows.Err()
}

func (s *Store) IsTracked(ctx context.Context, tmdbID int64) (bool, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM shows WHERE tmdb_id = ?`, tmdbID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// DeleteShow removes a show; seasons and episodes go with it through the
// schema's ON DELETE CASCADE.
func (s *Store) DeleteShow(ctx context.Context, showID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM shows WHERE id = ?`, showID)
	return err
}

// ---------- changing a show ----------

// changeShow is the one path every change to a show goes through. change does
// the writing and returns the id of the show, which an insert, a tick and a
// season mark only learn on the way. The rest is the same for all of them, so
// none can forget it: load the show as it now is, work out its category, save
// that, and return the show.
//
// It all shares one transaction, so the category is derived from the rows just
// written, the show returned is the one that was saved, and any error takes
// everything back. That transaction holds the pool's only connection, so change
// must use nothing but tx: a Store method would wait for it forever.
func (s *Store) changeShow(ctx context.Context, change func(tx *sql.Tx) (showID int64, err error)) (ShowDetail, error) {
	var detail ShowDetail
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		showID, err := change(tx)
		if err != nil {
			return err
		}
		if detail, err = loadDetail(ctx, tx, showID); err != nil {
			return err
		}
		detail.Category = deriveCategory(detail)
		_, err = tx.ExecContext(ctx,
			`UPDATE shows SET category = ? WHERE id = ?`, string(detail.Category), showID)
		return err
	})
	if err != nil {
		return ShowDetail{}, err
	}
	return detail, nil
}

// ---------- writing fetched metadata ----------

// InsertShow writes a brand new show together with every season and
// episode, in one transaction. All-or-nothing is the point: a half-written
// show would be tracked but empty, and re-adding it would then conflict.
func (s *Store) InsertShow(ctx context.Context, fetched *FetchedShow) (Show, error) {
	stamp := now()
	detail, err := s.changeShow(ctx, func(tx *sql.Tx) (int64, error) {
		// Ask again in here. App.track checked before fetching from
		// TMDB, which takes as long as it takes, so two adds of the same
		// show can both come through that check; this one is inside the
		// transaction doing the insert. Without it the UNIQUE constraint
		// answers instead and the loser gets a 500, for something the add
		// page already has a message for.
		var existing int64
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM shows WHERE tmdb_id = ?`, fetched.TMDBID).Scan(&existing)
		if err == nil {
			return 0, errAlreadyTracked
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}

		res, err := tx.ExecContext(ctx,
			`INSERT INTO shows (tmdb_id, name, overview, poster_path, backdrop_path,
			                    tmdb_status, category, added_at, last_refreshed_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			fetched.TMDBID, fetched.Name, null(fetched.Overview), null(fetched.PosterPath),
			null(fetched.BackdropPath), null(fetched.TMDBStatus), string(Watchlist), stamp, stamp)
		if err != nil {
			return 0, err
		}
		showID, err := res.LastInsertId()
		if err != nil {
			return 0, err
		}
		return showID, writeSeasons(ctx, tx, showID, fetched)
	})
	return detail.Show, err
}

// ApplyRefresh re-writes an existing show's metadata, seasons and episodes
// in one transaction, leaving the show holding what TMDB reported. Watched
// marks survive, even on episodes TMDB has dropped; new episodes arrive
// unwatched; dropped seasons and episodes that were not watched are removed.
func (s *Store) ApplyRefresh(ctx context.Context, showID int64, fetched *FetchedShow) (Show, error) {
	detail, err := s.changeShow(ctx, func(tx *sql.Tx) (int64, error) {
		_, err := tx.ExecContext(ctx,
			`UPDATE shows SET name = ?, overview = ?, poster_path = ?, backdrop_path = ?,
			                  tmdb_status = ?, last_refreshed_at = ?
			 WHERE id = ?`,
			fetched.Name, null(fetched.Overview), null(fetched.PosterPath),
			null(fetched.BackdropPath), null(fetched.TMDBStatus), now(), showID)
		if err != nil {
			return 0, err
		}
		return showID, writeSeasons(ctx, tx, showID, fetched)
	})
	return detail.Show, err
}

// writeSeasons upserts every season and its episodes, then removes the stored
// ones reconcile names. An answer reconcile refuses is an error, which rolls
// the caller's transaction back. Specials (season 0) are stored like any other
// season; they are only excluded when the category is derived.
//
// One statement per row rather than chunked multi-row ones: this driver is
// in-process, so there is no round trip to save.
func writeSeasons(ctx context.Context, tx *sql.Tx, showID int64, fetched *FetchedShow) error {
	// Read through the transaction that deletes, so an episode ticked while
	// TMDB was still answering counts as watched.
	stored, err := loadDetail(ctx, tx, showID)
	if err != nil {
		return err
	}
	removeEpisodes, removeSeasons, err := reconcile(stored.Seasons, fetched)
	if err != nil {
		return err
	}

	upsertEpisode, err := tx.PrepareContext(ctx,
		`INSERT INTO episodes (season_id, tmdb_episode_number, name, air_date, watched)
		 VALUES (?, ?, ?, ?, 0)
		 ON CONFLICT(season_id, tmdb_episode_number)
		 DO UPDATE SET name = excluded.name, air_date = excluded.air_date`)
	if err != nil {
		return err
	}
	defer upsertEpisode.Close()

	for _, season := range fetched.Seasons {
		var seasonID int64
		err := tx.QueryRowContext(ctx,
			`INSERT INTO seasons (show_id, tmdb_season_number, name, episode_count)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(show_id, tmdb_season_number)
			 DO UPDATE SET name = excluded.name, episode_count = excluded.episode_count
			 RETURNING id`,
			showID, season.Number, null(season.Name), season.EpisodeCount).Scan(&seasonID)
		if err != nil {
			return err
		}

		for _, episode := range season.Episodes {
			if _, err := upsertEpisode.ExecContext(ctx,
				seasonID, episode.Number, null(episode.Name), null(episode.AirDate)); err != nil {
				return err
			}
		}
	}

	for _, id := range removeEpisodes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE id = ?`, id); err != nil {
			return err
		}
	}
	for _, id := range removeSeasons {
		if _, err := tx.ExecContext(ctx, `DELETE FROM seasons WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

// ---------- marking watched ----------

// SetEpisodeWatched sets one episode's watched flag to the value asked for,
// rather than flipping whatever is stored: the page that asked may be out of
// date. It does not ask whether the episode has aired: the user picked this one.
func (s *Store) SetEpisodeWatched(ctx context.Context, episodeID int64, watched bool) (WatchUpdate, error) {
	var seasonID int64
	detail, err := s.changeShow(ctx, func(tx *sql.Tx) (showID int64, err error) {
		// One lookup for both facts. The episode's season is needed to
		// report the change and the season's show to recompute the
		// category, and `season_id` is a foreign key, so the join can only
		// drop a row the episode table does not have either.
		err = tx.QueryRowContext(ctx,
			`SELECT e.season_id, s.show_id
			 FROM episodes e JOIN seasons s ON e.season_id = s.id
			 WHERE e.id = ?`, episodeID).Scan(&seasonID, &showID)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, errNotFound
		}
		if err != nil {
			return 0, err
		}
		return showID, setWatched(ctx, tx, watched, episodeID)
	})
	return WatchUpdate{Show: detail.Show, Seasons: onlySeason(detail.Seasons, seasonID)}, err
}

// MarkSeason marks every aired episode of one season watched.
func (s *Store) MarkSeason(ctx context.Context, seasonID int64) (WatchUpdate, error) {
	detail, err := s.changeShow(ctx, func(tx *sql.Tx) (showID int64, err error) {
		err = tx.QueryRowContext(ctx,
			`SELECT show_id FROM seasons WHERE id = ?`, seasonID).Scan(&showID)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, errNotFound
		}
		if err != nil {
			return 0, err
		}
		stored, err := loadDetail(ctx, tx, showID)
		if err != nil {
			return 0, err
		}
		return showID, markAired(ctx, tx, stored.Show, onlySeason(stored.Seasons, seasonID))
	})
	return WatchUpdate{Show: detail.Show, Seasons: onlySeason(detail.Seasons, seasonID)}, err
}

// MarkShow marks every aired episode of every season watched, specials
// included - the user asked for all of them.
func (s *Store) MarkShow(ctx context.Context, showID int64) (WatchUpdate, error) {
	detail, err := s.changeShow(ctx, func(tx *sql.Tx) (int64, error) {
		stored, err := loadDetail(ctx, tx, showID)
		if err != nil {
			return 0, err
		}
		return showID, markAired(ctx, tx, stored.Show, stored.Seasons)
	})
	return WatchUpdate{Show: detail.Show, Seasons: detail.Seasons}, err
}

// onlySeason narrows a show's seasons to the one a tick or a season mark is
// about.
func onlySeason(seasons []SeasonDetail, seasonID int64) []SeasonDetail {
	return slices.DeleteFunc(seasons, func(season SeasonDetail) bool { return season.ID != seasonID })
}

// markAired marks every episode of these seasons that has aired as of today,
// in UTC.
func markAired(ctx context.Context, tx *sql.Tx, show Show, seasons []SeasonDetail) error {
	today := today()
	var aired []int64
	for _, season := range seasons {
		for _, episode := range season.Episodes {
			if hasAired(show, episode, today) {
				aired = append(aired, episode.ID)
			}
		}
	}
	return setWatched(ctx, tx, true, aired...)
}

// setWatched stores the same mark, made at the same moment, on every episode
// given. `AND watched != ?` passes over the episodes that already have it, which
// keeps their original watch time: marking again must not rewrite history.
func setWatched(ctx context.Context, tx *sql.Tx, watched bool, episodeIDs ...int64) error {
	// Unwatching clears the timestamp: an unwatched episode has no watch time.
	var watchedAt any
	if watched {
		watchedAt = now()
	}
	for _, id := range episodeIDs {
		if _, err := tx.ExecContext(ctx,
			`UPDATE episodes SET watched = ?, watched_at = ?
			 WHERE id = ? AND watched != ?`,
			watched, watchedAt, id, watched); err != nil {
			return err
		}
	}
	return nil
}

// ---------- plumbing ----------

// inTx runs fn in a transaction, committing on success and rolling back on
// any error or panic.
func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// scanner is satisfied by both *sql.Row and *sql.Rows, so a row can be
// decoded the same way whether it came from a single lookup or a loop.
type scanner interface {
	Scan(dest ...any) error
}

func scanShow(src scanner) (Show, error) {
	var (
		show                                                    Show
		overview, poster, backdrop, tmdbStatus, lastRefreshedAt sql.NullString
		category                                                string
	)
	err := src.Scan(&show.ID, &show.TMDBID, &show.Name, &overview, &poster, &backdrop,
		&tmdbStatus, &category, &show.AddedAt, &lastRefreshedAt)
	if err != nil {
		return Show{}, err
	}
	show.Overview = overview.String
	show.PosterPath = poster.String
	show.BackdropPath = backdrop.String
	show.TMDBStatus = tmdbStatus.String
	show.LastRefreshedAt = lastRefreshedAt.String

	// A category outside the four is only possible in a hand-edited
	// database. Reading it as Watchlist keeps the show visible on the
	// dashboard instead of hiding it under a tab that doesn't exist.
	parsed, ok := ParseCategory(category)
	if !ok {
		parsed = Watchlist
	}
	show.Category = parsed
	return show, nil
}

func scanEpisode(src scanner) (Episode, error) {
	var (
		episode            Episode
		name, air, watched sql.NullString
	)
	err := src.Scan(&episode.ID, &episode.SeasonID, &episode.EpisodeNumber,
		&name, &air, &episode.Watched, &watched)
	if err != nil {
		return Episode{}, err
	}
	episode.Name = name.String
	episode.AirDate = air.String
	episode.WatchedAt = watched.String
	return episode, nil
}

// null stores "" as SQL NULL, so a field TMDB omitted reads back as absent
// rather than as an empty string.
func null(s string) any {
	if s == "" {
		return nil
	}
	return s
}
