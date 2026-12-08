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

// AgentTask is the current observed state of one task on an agent. Generation is
// desired state; ObservedGeneration is processed state, including failed
// reconciliation. Conditions retain that outcome independently of execution.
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

	ExitCode   *int32               `json:"exit_code,omitempty"`
	Conditions []AgentTaskCondition `json:"conditions"`
}

// AgentTaskList is the observed tasks of an agent.
type AgentTaskList struct {
	Tasks []AgentTask `json:"tasks"`
	Total int         `json:"total"`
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
