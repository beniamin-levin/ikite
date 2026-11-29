package store

import (
	"database/sql"
	"time"
)

// RainCast is one radar frame's rain forecast; see migrations/034_rain.sql.
type RainCast struct {
	FrameAt, FetchedAt time.Time
	StartMin, EndMin   *float64
	EndOpen            bool
	PeakDBZ            *int
	PeakMMH, MeanMMH   *float64
	TotalMM            *float64
	SpeedKmh           *float64
	HeadingDeg         *float64
	DistKm, BearingDeg *float64
	Scale              float64
	Curve              string
}

func (s *Store) UpsertRainCast(c RainCast) error { return s.upsertRainCast("rain_cast", c) }

// UpsertIMSRainCast stores an IMS radar frame's forecast (rain_cast_ims).
func (s *Store) UpsertIMSRainCast(c RainCast) error { return s.upsertRainCast("rain_cast_ims", c) }

func (s *Store) upsertRainCast(table string, c RainCast) error {
	_, err := s.DB.Exec(`REPLACE INTO `+table+` (frame_at, fetched_at, start_min, end_min, end_open, peak_dbz, peak_mmh, mean_mmh,
		total_mm, speed_kmh, heading_deg, dist_km, bearing_deg, scale, curve) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.FrameAt, c.FetchedAt, c.StartMin, c.EndMin, c.EndOpen, c.PeakDBZ, c.PeakMMH, c.MeanMMH,
		c.TotalMM, c.SpeedKmh, c.HeadingDeg, c.DistKm, c.BearingDeg, c.Scale, nullStr(c.Curve))
	return err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

const rainCastCols = `frame_at, fetched_at, start_min, end_min, end_open, peak_dbz, peak_mmh, mean_mmh, total_mm,
	speed_kmh, heading_deg, dist_km, bearing_deg, scale, COALESCE(curve, '')`

func scanRainCast(sc interface{ Scan(...any) error }) (RainCast, error) {
	var c RainCast
	var peak sql.NullInt64
	err := sc.Scan(&c.FrameAt, &c.FetchedAt, &c.StartMin, &c.EndMin, &c.EndOpen, &peak, &c.PeakMMH, &c.MeanMMH, &c.TotalMM,
		&c.SpeedKmh, &c.HeadingDeg, &c.DistKm, &c.BearingDeg, &c.Scale, &c.Curve)
	if peak.Valid {
		v := int(peak.Int64)
		c.PeakDBZ = &v
	}
	return c, err
}

// LatestRainCast returns the newest frame's forecast, nil when there is none.
func (s *Store) LatestRainCast() (*RainCast, error) { return s.latestRainCast("rain_cast") }

// LatestIMSRainCast returns the newest IMS frame's forecast, nil when there is none.
func (s *Store) LatestIMSRainCast() (*RainCast, error) { return s.latestRainCast("rain_cast_ims") }

func (s *Store) latestRainCast(table string) (*RainCast, error) {
	row := s.DB.QueryRow(`SELECT ` + rainCastCols + ` FROM ` + table + ` ORDER BY frame_at DESC LIMIT 1`)
	c, err := scanRainCast(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// ListRainCasts returns the forecasts of frames in [from, to], oldest first.
func (s *Store) ListRainCasts(from, to time.Time) ([]RainCast, error) {
	rows, err := s.DB.Query(`SELECT `+rainCastCols+` FROM rain_cast WHERE frame_at >= ? AND frame_at <= ? ORDER BY frame_at`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RainCast
	for rows.Next() {
		c, err := scanRainCast(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RainReport is when rain really started ("start") or stopped ("end"), or
// that a forecast rain never came ("none").
type RainReport struct {
	ID         int64
	Kind       string
	At         time.Time
	ReceivedAt time.Time
	Source     string
	Text       string
}

func (s *Store) InsertRainReport(r RainReport) (int64, error) {
	res, err := s.DB.Exec(`INSERT INTO rain_report (kind, at, received_at, source, text) VALUES (?, ?, ?, ?, ?)`,
		r.Kind, r.At, r.ReceivedAt, r.Source, r.Text)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListRainReports returns the reports with at in [from, to], oldest first.
func (s *Store) ListRainReports(from, to time.Time) ([]RainReport, error) {
	rows, err := s.DB.Query(`SELECT id, kind, at, received_at, source, text FROM rain_report WHERE at >= ? AND at <= ? ORDER BY at`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RainReport
	for rows.Next() {
		var r RainReport
		if err := rows.Scan(&r.ID, &r.Kind, &r.At, &r.ReceivedAt, &r.Source, &r.Text); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RainModelHour is the model's rain for the hour starting at Period.
type RainModelHour struct {
	Period time.Time
	MM     float64
	Prob   *int
}

// ReplaceRainModel stores a fresh model run: hours from its first hour on are
// replaced.
func (s *Store) ReplaceRainModel(hours []RainModelHour, fetched time.Time) error {
	if len(hours) == 0 {
		return nil
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM rain_model WHERE period >= ? OR period < ?`, hours[0].Period, hours[0].Period.AddDate(0, 0, -14)); err != nil {
		return err
	}
	for _, h := range hours {
		if _, err := tx.Exec(`INSERT INTO rain_model (period, mm, prob, fetched_at) VALUES (?, ?, ?, ?)`, h.Period, h.MM, h.Prob, fetched); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListRainModel returns the model hours in [from, to], oldest first, and when
// they were fetched.
func (s *Store) ListRainModel(from, to time.Time) ([]RainModelHour, time.Time, error) {
	rows, err := s.DB.Query(`SELECT period, mm, prob, fetched_at FROM rain_model WHERE period >= ? AND period <= ? ORDER BY period`, from, to)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	var out []RainModelHour
	var fetched time.Time
	for rows.Next() {
		var h RainModelHour
		var p sql.NullInt64
		var f time.Time
		if err := rows.Scan(&h.Period, &h.MM, &p, &f); err != nil {
			return nil, time.Time{}, err
		}
		if p.Valid {
			v := int(p.Int64)
			h.Prob = &v
		}
		if f.After(fetched) {
			fetched = f
		}
		out = append(out, h)
	}
	return out, fetched, rows.Err()
}
