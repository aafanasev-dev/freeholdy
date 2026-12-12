-- The freeholdy schema, byte-identical to what SQLAlchemy create_all produced in the
-- Python server (internal/testdata/schema.sql is the captured original). Statements are
-- separated by a line holding only ';' and listed parents first.

CREATE TABLE projects (
	id INTEGER NOT NULL, 
	name VARCHAR NOT NULL, 
	type VARCHAR NOT NULL, 
	deploy_mode VARCHAR NOT NULL, 
	created_at DATETIME, 
	subdomain VARCHAR, 
	custom_domain VARCHAR, 
	local_port INTEGER, 
	container_port INTEGER, 
	dockerfile_path VARCHAR, 
	image_name VARCHAR, 
	container_name VARCHAR, 
	ssl_enabled BOOLEAN, 
	websocket BOOLEAN, 
	compose_path VARCHAR, 
	git_url VARCHAR, 
	git_branch VARCHAR, 
	source VARCHAR, 
	backup_limit INTEGER NOT NULL, 
	version_counter INTEGER NOT NULL, 
	display_order INTEGER NOT NULL, 
	node_id INTEGER,
	freeholdy_version VARCHAR,
	backup_display_order INTEGER,
	plugin_name VARCHAR,
	plugin_staged_version VARCHAR,
	PRIMARY KEY (id),
	UNIQUE (local_port)
)
;
CREATE TABLE tokens (
	id INTEGER NOT NULL, 
	name VARCHAR NOT NULL, 
	token_hash VARCHAR NOT NULL, 
	created_at DATETIME, 
	active BOOLEAN, 
	role VARCHAR NOT NULL, 
	PRIMARY KEY (id), 
	UNIQUE (token_hash)
)
;
CREATE TABLE token_projects (
	token_id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, 
	PRIMARY KEY (token_id, project_id), 
	FOREIGN KEY(token_id) REFERENCES tokens (id), 
	FOREIGN KEY(project_id) REFERENCES projects (id)
)
;
CREATE TABLE compose_services (
	id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, 
	name VARCHAR NOT NULL, 
	exposed BOOLEAN NOT NULL, 
	subdomain VARCHAR, 
	custom_domain VARCHAR, 
	local_port INTEGER, 
	container_port INTEGER, 
	container_name VARCHAR NOT NULL, 
	ssl_enabled BOOLEAN, 
	websocket BOOLEAN, 
	proxy VARCHAR NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(project_id) REFERENCES projects (id), 
	UNIQUE (local_port)
)
;
CREATE TABLE project_versions (
	id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, 
	version INTEGER NOT NULL, 
	image_name VARCHAR, 
	container_name VARCHAR, 
	local_port INTEGER, 
	status VARCHAR NOT NULL, 
	created_at DATETIME, 
	plugin_version VARCHAR,
	PRIMARY KEY (id), 
	FOREIGN KEY(project_id) REFERENCES projects (id)
)
;
CREATE TABLE project_env_files (
	id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, 
	service_name VARCHAR NOT NULL, 
	content TEXT NOT NULL, 
	updated_at DATETIME, 
	PRIMARY KEY (id), 
	UNIQUE (project_id, service_name), 
	FOREIGN KEY(project_id) REFERENCES projects (id)
)
;
CREATE TABLE backups (
	id INTEGER NOT NULL, 
	project_id INTEGER, 
	version INTEGER, 
	kind VARCHAR NOT NULL, 
	imported BOOLEAN NOT NULL, 
	filename VARCHAR NOT NULL, 
	size_bytes INTEGER, 
	sha256 VARCHAR, 
	has_images BOOLEAN NOT NULL, 
	has_volumes BOOLEAN NOT NULL, 
	has_env BOOLEAN NOT NULL, 
	has_project BOOLEAN NOT NULL, 
	status VARCHAR NOT NULL, 
	message TEXT NOT NULL, 
	created_at DATETIME, 
	set_id INTEGER, 
	PRIMARY KEY (id), 
	FOREIGN KEY(project_id) REFERENCES projects (id)
)
;
CREATE TABLE backup_configs (
	id INTEGER NOT NULL, 
	project_id INTEGER, 
	enabled BOOLEAN NOT NULL, 
	schedule_cron VARCHAR, 
	on_deploy BOOLEAN NOT NULL, 
	keep_local INTEGER NOT NULL, 
	keep_remote INTEGER NOT NULL, 
	include_volumes BOOLEAN NOT NULL, 
	last_run_at DATETIME, 
	last_status VARCHAR, 
	last_message TEXT NOT NULL, 
	created_at DATETIME, 
	updated_at DATETIME, 
	targets TEXT NOT NULL, 
	home VARCHAR, 
	PRIMARY KEY (id), 
	UNIQUE (project_id), 
	FOREIGN KEY(project_id) REFERENCES projects (id)
)
;
CREATE TABLE nodes (
	id INTEGER NOT NULL, 
	name VARCHAR NOT NULL, 
	wg_pubkey VARCHAR NOT NULL, 
	wg_ip VARCHAR NOT NULL, 
	agent_port INTEGER NOT NULL, 
	agent_addr VARCHAR, 
	secret VARCHAR NOT NULL, 
	hardware TEXT NOT NULL, 
	endpoint VARCHAR, 
	public_ip VARCHAR, 
	registered_at DATETIME, 
	last_seen_at DATETIME, 
	self_update BOOLEAN NOT NULL DEFAULT 0, 
	update_offered_at DATETIME, 
	update_error VARCHAR, 
	PRIMARY KEY (id), 
	UNIQUE (name), 
	UNIQUE (wg_ip)
)
;
CREATE UNIQUE INDEX ix_projects_name ON projects (name)
;
CREATE TABLE backup_sets (
	id INTEGER NOT NULL, 
	name VARCHAR NOT NULL, 
	kind VARCHAR NOT NULL, 
	deploy_mode VARCHAR, 
	plugin VARCHAR, 
	node_id INTEGER, 
	project_id INTEGER, 
	orphaned_at DATETIME, 
	created_at DATETIME, 
	PRIMARY KEY (id)
)
;
CREATE TABLE backup_copies (
	id INTEGER NOT NULL, 
	backup_id INTEGER NOT NULL, 
	location VARCHAR NOT NULL, 
	status VARCHAR NOT NULL, 
	path VARCHAR, 
	sha256 VARCHAR, 
	message TEXT NOT NULL, 
	attempts INTEGER NOT NULL, 
	next_try_at DATETIME, 
	created_at DATETIME, 
	PRIMARY KEY (id), 
	FOREIGN KEY(backup_id) REFERENCES backups (id)
)
;
