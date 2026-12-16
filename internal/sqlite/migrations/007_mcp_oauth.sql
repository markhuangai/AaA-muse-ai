-- All timestamps are UTC Unix microseconds. Clear-text credentials never
-- enter these tables. The issuer identifies its single /mcp resource.
CREATE TABLE aaa_oauth_clients (
  id TEXT PRIMARY KEY, issuer TEXT NOT NULL, method TEXT NOT NULL,
  secret_hash BLOB NOT NULL, callbacks TEXT NOT NULL,
  issued_at INTEGER NOT NULL, linked INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX aaa_oauth_unused_clients ON aaa_oauth_clients(linked, issued_at);
CREATE INDEX aaa_oauth_clients_credential ON aaa_oauth_clients(secret_hash);
CREATE TABLE aaa_oauth_flows (
  id TEXT PRIMARY KEY, issuer TEXT NOT NULL, client_id TEXT NOT NULL REFERENCES aaa_oauth_clients(id),
  redirect_uri TEXT NOT NULL, scope TEXT NOT NULL, state TEXT NOT NULL, state_present INTEGER NOT NULL,
  challenge TEXT NOT NULL, cookie_hash BLOB NOT NULL, csrf_hash BLOB NOT NULL, expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX aaa_oauth_flows_expiry ON aaa_oauth_flows(expires_at);
CREATE INDEX aaa_oauth_flows_client ON aaa_oauth_flows(client_id);
CREATE INDEX aaa_oauth_flows_cookie ON aaa_oauth_flows(cookie_hash);
CREATE INDEX aaa_oauth_flows_csrf ON aaa_oauth_flows(csrf_hash);
CREATE TABLE aaa_oauth_binding_epoch (singleton INTEGER PRIMARY KEY CHECK(singleton=1), revision INTEGER NOT NULL) STRICT;
INSERT INTO aaa_oauth_binding_epoch VALUES(1,0);
CREATE TABLE aaa_oauth_bindings (
  owner TEXT PRIMARY KEY, salt BLOB NOT NULL, verifier BLOB NOT NULL, created_at INTEGER NOT NULL
) STRICT;
CREATE TABLE aaa_oauth_codes (
  digest BLOB PRIMARY KEY, issuer TEXT NOT NULL, client_id TEXT NOT NULL REFERENCES aaa_oauth_clients(id),
  redirect_uri TEXT NOT NULL, scope TEXT NOT NULL, owner TEXT NOT NULL REFERENCES aaa_oauth_bindings(owner) ON DELETE CASCADE,
  challenge TEXT NOT NULL, expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX aaa_oauth_codes_expiry ON aaa_oauth_codes(expires_at);
CREATE INDEX aaa_oauth_codes_client ON aaa_oauth_codes(client_id);
CREATE TABLE aaa_oauth_grants (
  id TEXT PRIMARY KEY, issuer TEXT NOT NULL, client_id TEXT NOT NULL, redirect_uri TEXT NOT NULL,
  owner TEXT NOT NULL, scope TEXT NOT NULL, linked_at INTEGER NOT NULL, idle_expires_at INTEGER NOT NULL,
  last_used_at INTEGER, access_expires_at INTEGER NOT NULL, access_hash BLOB NOT NULL UNIQUE,
  version INTEGER NOT NULL DEFAULT 1, reason TEXT NOT NULL DEFAULT '',
  window_start INTEGER NOT NULL DEFAULT 0, rotations INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX aaa_oauth_grants_owner ON aaa_oauth_grants(owner, reason);
CREATE INDEX aaa_oauth_grants_expiry ON aaa_oauth_grants(idle_expires_at);
-- Retain each rotation, including the first one, until the family is inactive.
CREATE TABLE aaa_oauth_refresh (
  digest BLOB PRIMARY KEY, grant_id TEXT NOT NULL REFERENCES aaa_oauth_grants(id) ON DELETE CASCADE, version INTEGER NOT NULL
) STRICT;
CREATE INDEX aaa_oauth_refresh_family ON aaa_oauth_refresh(grant_id, version);
