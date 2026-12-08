package history

import (
	"github.com/soltiHQ/control-plane/internal/storage"
)

type ListQuery struct {
	Limit    int
	Cursor   string
	Criteria storage.ExecutionQueryCriteria
}

// CaptureResult counts what a write of terminal attempts did: the attempts it
// added, the ones it found archived already, and the rows retention pruned.
type CaptureResult struct {
	Added, Existing, Pruned int
}
