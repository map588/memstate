package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// vclock is the version vector of one memory: one counter for each host
// that changed the memory. A save of a change raises the counter of this
// host, so the clock of a version is at least the clock of each version
// that it changed. Two clocks that do not order are two changes that did
// not see each other: a conflict for the user, never a choice of memstate.
type vclock map[string]uint64

// leq reports whether a is at most b for each host: b saw each change of a.
func (a vclock) leq(b vclock) bool {
	for h, n := range a {
		if n > b[h] {
			return false
		}
	}
	return true
}

// less reports whether b saw each change of a and at least one more.
func (a vclock) less(b vclock) bool { return a.leq(b) && !b.leq(a) }

// joinClocks gives the smallest clock that is at least each of cs.
func joinClocks(cs ...vclock) vclock {
	out := vclock{}
	for _, c := range cs {
		for h, n := range c {
			out[h] = max(out[h], n)
		}
	}
	return out
}

// bump gives a copy of c with the counter of host raised by one.
func (c vclock) bump(host string) vclock {
	out := maps.Clone(c)
	if out == nil {
		out = vclock{}
	}
	out[host]++
	return out
}

// check refuses a clock that a save cannot write: no host, a host name
// that is not a directory name of a memory directory, or a zero counter.
func (c vclock) check() error {
	if len(c) == 0 {
		return fmt.Errorf("the clock names no host")
	}
	for _, h := range slices.Sorted(maps.Keys(c)) {
		if !portableSegment(h) {
			return fmt.Errorf("the clock names the host %q, which is not a portable name", h)
		}
		if c[h] == 0 {
			return fmt.Errorf("the clock gives the host %q the counter 0", h)
		}
	}
	return nil
}

// text gives the JSON form, with the hosts in order (encoding/json sorts
// the keys of a map), so one clock always has one text.
func (c vclock) text() string {
	b, err := json.Marshal(map[string]uint64(c))
	if err != nil {
		panic(err) // a map of strings to numbers always encodes
	}
	return string(b)
}
