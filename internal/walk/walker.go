package walk

import (
	"context"

	"github.com/jafo/dude/internal/model"
)

// Walker is the abstract filesystem walker contract. Each implementation
// (stdlib in Phase 1, linux in Phase 4, uring in Phase 5) drains a single
// root operand into the caller's sink channel; the caller owns and closes
// the sink. (SPEC § 6.3.)
//
// WalkRoot returns when:
//   - all jobs originating from this root have been processed and sent
//     (clean completion), OR
//   - ctx is cancelled (early return; batches in-flight to sink continue), OR
//   - the root job's open or readdir failed (returns the wrapped error; CLI
//     prints + exits 1 per SPEC § 3.5).
//
// The walker only sends DirBatch values on the sink; the channel type is
// model.ReducerInput because the CLI multiplexes RootEntry through the same
// channel for non-directory root operands.
type Walker interface {
	WalkRoot(ctx context.Context, opts model.WalkOptions, root model.RootSpec, sink chan<- model.ReducerInput) error
}
