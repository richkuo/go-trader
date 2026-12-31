package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"trading-scheduler/strategyengine"
)

const (
	optionSessionReadDelay    = time.Hour
	optionSessionSearchDays   = 7
	optionCalendarWarningDays = 180
)

//go:embed robinhood_option_calendar.json
var robinhoodOptionCalendarFile []byte

type optionCalendarTable struct {
	Calendar     string            `json:"calendar"`
	Library      string            `json:"library"`
	Version      string            `json:"library_version"`
	Command      string            `json:"command"`
	Zone         string            `json:"zone"`
	First        string            `json:"first_session"`
	Last         string            `json:"last_session"`
	RegularClose string            `json:"regular_close"`
	Holidays     []string          `json:"holidays"`
	EarlyCloses  map[string]string `json:"early_closes"`
}

type optionSessions struct {
	table       optionCalendarTable
	zone        *time.Location
	first, last time.Time
	regular     time.Duration
	holidays    map[time.Time]bool
	early       map[time.Time]time.Duration
}

type optionSession struct {
	Day    time.Time
	Cutoff time.Time
	Ready  time.Time
	Mapped bool
}

var robinhoodOptionSessions = sync.OnceValues(func() (*optionSessions, error) {
	return parseOptionSessions(robinhoodOptionCalendarFile)
})

func parseSessionClock(text string) (time.Duration, error) {
	at, err := time.Parse("15:04", text)
	if err != nil {
		return 0, fmt.Errorf("%q is not a time of day", text)
	}
	return time.Duration(at.Hour())*time.Hour + time.Duration(at.Minute())*time.Minute, nil
}

func isWeekday(day time.Time) bool {
	return day.Weekday() != time.Saturday && day.Weekday() != time.Sunday
}

func parseOptionSessions(raw []byte) (*optionSessions, error) {
	malformed := func(err error) (*optionSessions, error) {
		return nil, fmt.Errorf("session unresolved: the option calendar table is not usable: %w", err)
	}
	s := &optionSessions{holidays: map[time.Time]bool{}, early: map[time.Time]time.Duration{}}
	if err := json.Unmarshal(raw, &s.table); err != nil {
		return malformed(err)
	}
	var err, errs error
	day := func(text string) time.Time {
		at, err := time.Parse(time.DateOnly, text)
		if err == nil && !isWeekday(at) {
			err = fmt.Errorf("%s is not a weekday", text)
		}
		errs = errors.Join(errs, err)
		return at
	}
	if s.zone, err = time.LoadLocation(s.table.Zone); err != nil || s.table.Zone == "" {
		return malformed(fmt.Errorf("unknown zone %q", s.table.Zone))
	}
	if s.regular, err = parseSessionClock(s.table.RegularClose); err != nil {
		return malformed(err)
	}
	s.first, s.last = day(s.table.First), day(s.table.Last)
	for _, text := range s.table.Holidays {
		s.holidays[day(text)] = true
	}
	for text, clock := range s.table.EarlyCloses {
		closes, err := parseSessionClock(clock)
		at := day(text)
		if err == nil && closes >= s.regular {
			err = fmt.Errorf("the early close %s on %s is not before %s", clock, text, s.table.RegularClose)
		}
		errs = errors.Join(errs, err)
		s.early[at] = closes
	}
	for at := range s.holidays {
		if at.Before(s.first) || at.After(s.last) {
			errs = errors.Join(errs, fmt.Errorf("the holiday %s is outside the table", at.Format(time.DateOnly)))
		}
	}
	if errs == nil {
		sessions := []time.Time{s.first, s.last}
		for at := range s.early {
			sessions = append(sessions, at)
		}
		if slices.ContainsFunc(sessions, func(at time.Time) bool { return !s.open(at) }) || s.table.Calendar == "" {
			errs = errors.New("a first, last or early session is not a session")
		}
	}
	if errs != nil {
		return malformed(errs)
	}
	return s, nil
}

func (s *optionSessions) open(day time.Time) bool {
	return isWeekday(day) && !s.holidays[day] && !day.Before(s.first) && !day.After(s.last)
}

func (s *optionSessions) closing(day time.Time) time.Time {
	clock, early := s.early[day]
	if !early {
		clock = s.regular
	}
	return time.Date(day.Year(), day.Month(), day.Day(), int(clock/time.Hour), int(clock%time.Hour/time.Minute), 0, 0, s.zone).UTC()
}

func (s *optionSessions) lastTraded(at time.Time) (time.Time, bool) {
	today := civilDate(at.In(s.zone))
	for day := today; today.Sub(day) <= optionSessionSearchDays*24*time.Hour; day = day.AddDate(0, 0, -1) {
		if !s.open(day) || at.Before(time.Date(day.Year(), day.Month(), day.Day(), 9, 30, 0, 0, s.zone)) {
			continue
		}
		if closing := s.closing(day); at.After(closing) {
			return closing, true
		}
		return at, true
	}
	return time.Time{}, false
}

func (s *optionSessions) resolve(expiry string) (optionSession, error) {
	day, err := time.Parse(time.DateOnly, expiry)
	if err != nil {
		return optionSession{}, fmt.Errorf("session unresolved: expiry %s is not a YYYY-MM-DD date", strategyengine.PythonRepr(expiry))
	}
	if day.Before(s.first) || day.After(s.last) {
		return optionSession{}, fmt.Errorf("session unresolved: expiry %s is outside the %s calendar bounds %s..%s", expiry, s.table.Calendar, s.table.First, s.table.Last)
	}
	at := day
	for !s.open(at) {
		if at = at.AddDate(0, 0, -1); day.Sub(at) > optionSessionSearchDays*24*time.Hour {
			return optionSession{}, fmt.Errorf("session unresolved: no %s session within %d days before non-session expiry %s", s.table.Calendar, optionSessionSearchDays, expiry)
		}
	}
	cutoff := s.closing(at)
	return optionSession{Day: at, Cutoff: cutoff, Ready: cutoff.Add(optionSessionReadDelay), Mapped: !at.Equal(day)}, nil
}

func (s *optionSessions) nextAfter(day time.Time) (time.Time, bool) {
	if day.Before(s.first) {
		return time.Time{}, false
	}
	for at := day.AddDate(0, 0, 1); !at.After(s.last); at = at.AddDate(0, 0, 1) {
		if s.open(at) {
			return at, true
		}
	}
	return time.Time{}, false
}

func resolveRobinhoodSession(expiry string) (optionSession, error) {
	sessions, err := robinhoodOptionSessions()
	if err != nil {
		return optionSession{}, err
	}
	return sessions.resolve(expiry)
}

func robinhoodOptionCalendarWarning(cfg *Config, now time.Time) string {
	if !anyRobinhoodOptions(cfg) {
		return ""
	}
	sessions, err := robinhoodOptionSessions()
	if err != nil {
		return fmt.Sprintf("Robinhood options open nothing, and a leg with no saved cutoff stays held: %v", err)
	}
	if now.Before(sessions.last.AddDate(0, 0, -optionCalendarWarningDays)) {
		return ""
	}
	return fmt.Sprintf("the table of New York sessions for Robinhood options ends on %s; an entry with a later expiry is refused and a leg with a later expiry cannot settle. Install a release with a newer table", sessions.table.Last)
}
