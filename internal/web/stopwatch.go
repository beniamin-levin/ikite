package web

import (
	"fmt"
	"strings"
	"time"
)

// stopwatch times the steps of a handler for the Server-Timing header, which
// browsers show in the network panel.
type stopwatch struct {
	last  time.Time
	parts []string
}

func newStopwatch() *stopwatch { return &stopwatch{last: time.Now()} }

func (sw *stopwatch) lap(name string) {
	now := time.Now()
	sw.parts = append(sw.parts, fmt.Sprintf("%s;dur=%.1f", name, float64(now.Sub(sw.last).Microseconds())/1000))
	sw.last = now
}

func (sw *stopwatch) String() string { return strings.Join(sw.parts, ", ") }
