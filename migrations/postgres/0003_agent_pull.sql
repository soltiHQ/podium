-- podium's schema, version 3: the state agents pull and report. A row is the
-- ID, its creation time and the body, the protojson of the snapshot message,
-- which carries every field. It only adds tables: the podium of version 2 runs
-- on the schema this file leaves.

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

-- The version this file brings the schema to: the last statement of every
-- migration file, see migrations/README.md.
INSERT INTO podium_schema_migrations (version) VALUES (3) ON CONFLICT (version) DO NOTHING;
