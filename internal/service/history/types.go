package history

import (
	"github.com/soltiHQ/control-plane/internal/storage"
)

type ListQuery struct {
	Limit    int
	Cursor   string
	Criteria storage.ExecutionQueryCriteria
}
