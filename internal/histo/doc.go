// Package histo holds the size-bucket, per-extension, and depth/fanout
// histogram accumulators. Each is updated inside the Reducer (no separate
// goroutines, no sync.Map). See SPEC.md § 6.6 and § 9.3.
package histo
