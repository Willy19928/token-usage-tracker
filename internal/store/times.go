package store

import (
	"context"
	"fmt"
	"os"
	"time"

	"tokenusage/internal/sqlitedb"
	"tokenusage/internal/timezone"
)

func (s *Store) Location() *time.Location {
	if s.location != nil {
		return s.location
	}
	return time.Local
}

// HourStart is the start of t's hour in t's own zone; two hours that share a
// clock reading when clocks go back stay apart.
func HourStart(t time.Time) time.Time {
	return t.Add(-time.Duration(t.Minute())*time.Minute - time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
}

// initTimezone settles the zone days and hours are counted in when the ledger
// is made; it stays as it is after that.
func (s *Store) initTimezone(ctx context.Context) error {
	return s.write(ctx, func(tx sqlitedb.Querier) error {
		name, err := sqlitedb.Meta(ctx, tx, "accounting_timezone")
		if err != nil {
			return err
		}
		settled := name != ""
		if !settled {
			if name = os.Getenv("TOKEN_USAGE_TIMEZONE"); name == "" {
				name = timezone.Detect()
			}
		}
		if err := s.countIn(name); err != nil {
			return err
		}
		if settled {
			return nil
		}
		return sqlitedb.SetMeta(ctx, tx, "accounting_timezone", name)
	})
}

// countIn sets the zone days and hours are counted in.
func (s *Store) countIn(name string) (err error) {
	if s.location, err = time.LoadLocation(name); err != nil {
		return fmt.Errorf("invalid accounting timezone: %w", err)
	}
	return nil
}

// localTime is the day, the hour and the hour's start an event at t counts in;
// an event without a time has none.
func (s *Store) localTime(t time.Time) (date, hour string, start int64) {
	if t.IsZero() {
		return "", "", 0
	}
	local := t.In(s.Location())
	return local.Format("2006-01-02"), local.Format("2006-01-02T15"), HourStart(local).Unix()
}
