package board

// SQLite application_id ("KANB") identifying kanban board databases.
const application = 1262571074

// Canonical SQLite DDL schema for a board database.
const schema = `
CREATE TABLE IF NOT EXISTS tasks (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL,
  body TEXT NOT NULL DEFAULT '',
  assignee TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  priority INTEGER NOT NULL DEFAULT 0,
  created_by TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  started_at INTEGER,
  completed_at INTEGER,
  workspace_kind TEXT NOT NULL DEFAULT 'scratch',
  workspace_path TEXT NOT NULL DEFAULT '',
  branch TEXT NOT NULL DEFAULT '',
  claim TEXT NOT NULL DEFAULT '',
  tenant TEXT NOT NULL DEFAULT '',
  result TEXT NOT NULL DEFAULT '',
  idempotency_key TEXT NOT NULL DEFAULT '',
  failures INTEGER NOT NULL DEFAULT 0,
  last_failure TEXT NOT NULL DEFAULT '',
  max_runtime INTEGER NOT NULL DEFAULT 0,
  max_retries INTEGER NOT NULL DEFAULT 0,
  heartbeat_at INTEGER,
  current_run INTEGER,
  skills TEXT NOT NULL DEFAULT '[]',
  model TEXT NOT NULL DEFAULT '',
  provider TEXT NOT NULL DEFAULT '',
  effort TEXT NOT NULL DEFAULT '',
  goal INTEGER NOT NULL DEFAULT 0,
  goal_turns INTEGER NOT NULL DEFAULT 0,
  session TEXT NOT NULL DEFAULT '',
  block_kind TEXT NOT NULL DEFAULT '',
  block_recurrences INTEGER NOT NULL DEFAULT 0,
  contract TEXT NOT NULL DEFAULT 'local-only',
  scheduled_until INTEGER,
  role TEXT NOT NULL DEFAULT '',
  project TEXT NOT NULL DEFAULT '',
  writable TEXT NOT NULL DEFAULT '[]',
  author TEXT NOT NULL DEFAULT '',
  guard TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS task_links (
  parent_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  child_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  PRIMARY KEY (parent_id, child_id)
);
CREATE TABLE IF NOT EXISTS task_comments (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  author TEXT NOT NULL,
  body TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  run_id INTEGER
);
CREATE TABLE IF NOT EXISTS task_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  run_id INTEGER,
  kind TEXT NOT NULL,
  payload TEXT NOT NULL DEFAULT '{}',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS task_removals (
  event_id INTEGER PRIMARY KEY,
  task_id TEXT NOT NULL,
  title TEXT NOT NULL,
  assignee TEXT NOT NULL DEFAULT '',
  tenant TEXT NOT NULL DEFAULT '',
  payload TEXT NOT NULL DEFAULT '{}',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS board_meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS task_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  profile TEXT NOT NULL,
  lane TEXT NOT NULL DEFAULT 'ready',
  claim TEXT NOT NULL,
  session TEXT NOT NULL DEFAULT '',
  resumes INTEGER NOT NULL DEFAULT 0,
  turns INTEGER NOT NULL DEFAULT 0,
  max_runtime INTEGER NOT NULL DEFAULT 0,
  lease INTEGER NOT NULL DEFAULT 0,
  expires INTEGER,
  heartbeat_at INTEGER,
  started_at INTEGER NOT NULL,
  ended_at INTEGER,
  outcome TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '',
  metadata TEXT NOT NULL DEFAULT '{}',
  error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS task_attachments (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  filename TEXT NOT NULL,
  stored_path TEXT NOT NULL,
  content_type TEXT NOT NULL DEFAULT '',
  size INTEGER NOT NULL DEFAULT 0,
  uploaded_by TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS subscriptions (
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  place TEXT NOT NULL,
  chat TEXT NOT NULL,
  thread TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL DEFAULT 'dm',
  person TEXT NOT NULL DEFAULT '',
  scope TEXT NOT NULL DEFAULT '',
  profile TEXT NOT NULL,
  mode TEXT NOT NULL DEFAULT 'notify',
  created_at INTEGER NOT NULL,
  seen INTEGER NOT NULL DEFAULT 0,
  pinged INTEGER NOT NULL DEFAULT 0,
  failures INTEGER NOT NULL DEFAULT 0,
  author TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (task_id, place, chat, thread)
);
CREATE INDEX IF NOT EXISTS tasks_lane ON tasks(status, priority DESC, created_at);
CREATE INDEX IF NOT EXISTS tasks_assignee ON tasks(assignee, status);
CREATE INDEX IF NOT EXISTS tasks_tenant ON tasks(tenant);
CREATE INDEX IF NOT EXISTS tasks_key ON tasks(idempotency_key) WHERE idempotency_key != '';
CREATE INDEX IF NOT EXISTS tasks_session ON tasks(session) WHERE session != '';
CREATE INDEX IF NOT EXISTS tasks_project ON tasks(project) WHERE project != '';
CREATE INDEX IF NOT EXISTS links_child ON task_links(child_id);
CREATE INDEX IF NOT EXISTS comments_task ON task_comments(task_id, id);
CREATE INDEX IF NOT EXISTS events_task ON task_events(task_id, id);
CREATE INDEX IF NOT EXISTS events_run ON task_events(run_id, id);
CREATE INDEX IF NOT EXISTS events_kind ON task_events(kind, id);
CREATE INDEX IF NOT EXISTS runs_task ON task_runs(task_id, id);
CREATE INDEX IF NOT EXISTS runs_open ON task_runs(task_id) WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS attachments_task ON task_attachments(task_id, id);
CREATE INDEX IF NOT EXISTS subscriptions_profile ON subscriptions(profile);
`
