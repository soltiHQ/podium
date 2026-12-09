package restv1

// AgentTaskCondition preserves one agent controller condition. Status uses the
// SDK strings True, False and Unknown; it never substitutes for execution phase.
// LastTransitionTime is Unix milliseconds; nil preserves missing data.
type AgentTaskCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	ObservedGeneration uint64 `json:"observed_generation"`
	LastTransitionTime *int64 `json:"last_transition_time"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
}

// AgentTask is the current observed state of one task on an agent, as the agent
// last reported it. Generation is desired state; ObservedGeneration is
// processed state, including failed reconciliation. Conditions retain that
// outcome independently of execution. CreatedAt and UpdatedAt, the time of the
// last report, are Unix milliseconds. StoreID is the store whose label the task
// carries.
type AgentTask struct {
	CreatedAt int64 `json:"created_at"`
	UpdatedAt int64 `json:"updated_at"`
	Attempt   int   `json:"attempt"`

	UID                string `json:"uid"`
	Generation         uint64 `json:"generation"`
	ObservedGeneration uint64 `json:"observed_generation"`
	ID                 string `json:"id"`
	Slot               string `json:"slot"`
	Status             string `json:"status"`
	Error              string `json:"error,omitempty"`
	StoreID            string `json:"store_id,omitempty"`

	ExitCode   *int32               `json:"exit_code,omitempty"`
	Conditions []AgentTaskCondition `json:"conditions"`

	// Rollout is the rollout of the task's spec on the agent, whose manifest
	// gives Slot; nil for a task podium does not manage, which cannot be
	// cancelled.
	Rollout *RolloutEntry `json:"rollout,omitempty"`
}

// AgentTaskList is a page of the observed tasks of an agent, by name. Total
// counts the tasks that match, on every page; NextCursor, the name of the last
// task of the page, starts the next one, and is empty on the last.
type AgentTaskList struct {
	Tasks      []AgentTask `json:"tasks"`
	Total      int         `json:"total"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

// AgentTaskDetail is a task of an agent with the runs of it the archive holds,
// newest first.
type AgentTaskDetail struct {
	Task AgentTask      `json:"task"`
	Runs []AgentTaskRun `json:"runs"`
}

// AgentTaskRun represents a single execution attempt of a task.
type AgentTaskRun struct {
	WorkloadAPIVersion string `json:"workload_api_version,omitempty"`
	WorkloadKind       string `json:"workload_kind,omitempty"`
	FinishedAtPresent  bool   `json:"-"`
	Generation         uint64 `json:"generation"`
	StartedAt          int64  `json:"started_at"`
	FinishedAt         int64  `json:"finished_at,omitempty"`
	Attempt            int    `json:"attempt"`

	Status string `json:"status"`
	Error  string `json:"error,omitempty"`

	ExitCode *int32 `json:"exit_code,omitempty"`
}
