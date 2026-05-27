// Package testfix builds declarative fixture trees and precomputes per-row
// and total byte oracles for both disk-usage and apparent-size modes. The
// precomputation is the per-row oracle for hardlink fixtures where `du` does
// not promise lexical attribution. See SPEC.md § 11.1 and § 11.2.
package testfix
