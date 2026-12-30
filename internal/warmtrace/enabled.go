//go:build warmtrace

package warmtrace

import (
	"log"
	"time"
)

// Start accepts only fixed stage names. Never log identifiers or request data.
func Start(stage string) func() {
	start := time.Now()
	return func() { log.Printf("warmtrace stage=%s ns=%d", stage, time.Since(start).Nanoseconds()) }
}
