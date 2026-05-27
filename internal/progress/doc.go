// Package progress drives the live TTY progress line. It reads sampled atomic
// counters maintained by the Reducer (one update per DirBatch, not per file)
// and renders through the ConsoleWriter. See SPEC.md § 6.7.
package progress
