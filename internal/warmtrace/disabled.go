//go:build !warmtrace

// Package warmtrace instruments reserve preparation and handoff in diagnostic builds.
package warmtrace

// Normal builds inline both calls without reading a clock or allocating.
func Start(string) func() { return func() {} }
