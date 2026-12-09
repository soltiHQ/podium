-- podium's schema, version 3: the state agents pull and report. A row is the
-- ID, its creation time and the body, the protojson of the snapshot message,
-- which carries every field. It only adds tables: a podium of schema version 2
-- that already runs keeps running on the schema this file leaves, until it
-- restarts, as a podium refuses to start on a schema newer than its own. Going
-- back to version 2 needs the backup taken before this file was applied.

-- The store's identity and its store-wide counters: one row, under the ID
-- 'meta'.
CREATE TABLE podium_store_meta (
    id         bytea  PRIMARY KEY, -- 'meta'
    created_at bigint NOT NULL,    -- the time the store was created
    body       bytea  NOT NULL
);

-- The tasks agents reported, of this store and orphans: the ID is the agent's ID,
-- a NUL and the task's name.
CREATE TABLE podium_agent_tasks (
    id         bytea  PRIMARY KEY, -- agent ID, NUL, task name
    created_at bigint NOT NULL,    -- the time the task was created
    agent_id   bytea  NOT NULL,    -- the agent that reported the task
    body       bytea  NOT NULL
);
CREATE INDEX podium_agent_tasks_agent ON podium_agent_tasks (agent_id);

-- The captured output of the tasks agents ran, kept as bounded history: the ID
-- is the store meta's next_log_id at the append. The tail of a task reads by
-- the agent and the task UID, the eviction of a run by the run.
CREATE TABLE podium_logs (
    id         bigint   PRIMARY KEY, -- next_log_id of the store meta at the append
    created_at bigint   NOT NULL,    -- the time podium received the record
    agent_id   bytea    NOT NULL,    -- the agent that ran the task
    task_uid   bytea    NOT NULL,    -- the UID of the task
    run        bytea    NOT NULL,    -- agent ID, NUL, task UID, NUL, generation, NUL, attempt
    size       bigint   NOT NULL,    -- the line's bytes and 64, what the limits weigh
    kind       smallint NOT NULL,    -- 1 a line, 2 the start of an attempt, 3 its end, 4 dropped output
    stream     bigint   NOT NULL,    -- the output stream of a line
    seq        bigint   NOT NULL,    -- the sequence of a line within its stream
    body       bytea    NOT NULL
);
CREATE INDEX podium_logs_task ON podium_logs (agent_id, task_uid, id);
CREATE INDEX podium_logs_run ON podium_logs (run, id);

-- The version this file brings the schema to: the last statement of every
-- migration file, see migrations/README.md.
INSERT INTO podium_schema_migrations (version) VALUES (3) ON CONFLICT (version) DO NOTHING;
