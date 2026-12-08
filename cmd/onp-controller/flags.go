package main

import (
	"errors"
	"time"
)

// positiveDuration is a duration flag that rejects zero and negative values, so
// a mistyped setting stops the controller at start instead of quietly changing
// what it does.
type positiveDuration time.Duration

func (d *positiveDuration) String() string { return time.Duration(*d).String() }

func (d *positiveDuration) Set(s string) error {
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v <= 0 {
		return errors.New("must be greater than zero")
	}
	*d = positiveDuration(v)
	return nil
}
