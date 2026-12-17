"""Synthetic connectors. Connect only to the local TLS fixture; never follow a callback."""
import base64
from contextlib import contextmanager
from datetime import datetime, timedelta
import hashlib
from html.parser import HTMLParser
import http.client
from http.cookies import SimpleCookie
import json
import re
import secrets
import ssl
from urllib.parse import parse_qs, urlencode, urlsplit

from service import require


CHATGPT = "https://chatgpt.com/connector_platform_oauth_redirect"
GOOGLE = "https://oauth-redirect.googleusercontent.com/"
PROTECTED = "/.well-known/oauth-protected-resource"
CONNECTIONS = "/api/v1/portal/mcp-connections"
TOOLS = {"ask_muse", "generate_wav", "generate_video", "download_wav", "download_video"}


class Consent(HTMLParser):
    def __init__(self):
        super().__init__()
        self.fields = {}

    def handle_starttag(self, tag, attrs):
        field = dict(attrs)
        if tag == "input" and field.get("type") == "hidden":
            self.fields[field["name"]] = field["value"]


class Connector:
    def __init__(self, harness):
        self.h = harness
        self.origin = harness.proxy.origin
        self.resource = self.origin + "/mcp"
        self.context = ssl.create_default_context(cafile=harness.proxy.cert)
        require(urlsplit(self.origin).hostname == "localhost", "non-local TLS fixture")
        status, _, body = harness.api("/api/v1/portal/login", method="POST", data={"password": harness.portal})
        require(status == 200, "unable to observe grants via portal")
        self.session = json.loads(body)["session_token"]
        harness.secrets.append(self.session)

    @contextmanager
    def sibling(self):
        saved = self.h.proxy.target
        try:
            self.h.proxy.target = urlsplit(self.h.sibling_origin)
            yield
        finally:
            self.h.proxy.target = saved

    def request(self, path, *, headers=None, form=None, data=None):
        require(path.startswith("/") and not path.startswith("//"), "only fixture-relative paths are allowed")
        connection = http.client.HTTPSConnection("localhost", urlsplit(self.origin).port, context=self.context, timeout=15)
        headers = dict(headers or {})
        body = None
        if form is not None:
            body = urlencode(form).encode()
            headers["Content-Type"] = "application/x-www-form-urlencoded"
        if data is not None:
            body = json.dumps(data).encode()
            headers["Content-Type"] = "application/json"
        try:
            connection.request("GET" if body is None else "POST", path, body, headers)
            response = connection.getresponse()
            return response.status, response.headers, response.read()
        finally:
            connection.close()

    def denied(self, key=None):
        headers = {"Accept": "application/json, text/event-stream"}
        if key:
            headers["Authorization"] = "Bearer " + key
        status, reply, _ = self.request("/mcp", headers=headers, data={"jsonrpc": "2.0", "id": 1, "method": "ping"})
        challenge = reply.get("WWW-Authenticate", "")
        require(status == 401 and challenge.startswith("Bearer ") and 'scope="mcp"' in challenge and
                f'resource_metadata="{self.origin}{PROTECTED}/mcp"' in challenge, "missing MCP reconnect challenge")

    def discovery(self):
        self.denied()
        for suffix in ("/mcp", ""):
            status, _, body = self.request(PROTECTED + suffix)
            meta = json.loads(body)
            require(status == 200 and meta["resource"] == self.resource and meta["authorization_servers"] == [self.origin]
                    and meta["scopes_supported"] == ["mcp"], "protected-resource discovery mismatch")
        status, _, body = self.request("/.well-known/oauth-authorization-server")
        info = json.loads(body)
        require(status == 200 and info["issuer"] == self.origin and info["authorization_response_iss_parameter_supported"]
                and info["response_types_supported"] == ["code"] and info["code_challenge_methods_supported"] == ["S256"]
                and set(info["scopes_supported"]) == {"mcp", "offline_access"}
                and set(info["grant_types_supported"]) == {"authorization_code", "refresh_token"}
                and set(info["token_endpoint_auth_methods_supported"]) == {"none", "client_secret_basic", "client_secret_post"},
                "authorization-server metadata does not describe the connector flow")
        for field, endpoint in (("authorization", "authorize"), ("registration", "register"),
                                ("token", "token"), ("revocation", "revoke")):
            require(info[field + "_endpoint"] == self.origin + "/oauth/" + endpoint, "endpoint origin mismatch")

    def register(self, callback, method):
        data = {"redirect_uris": [callback], "token_endpoint_auth_method": method, "response_types": ["code"],
                "grant_types": ["authorization_code", "refresh_token"], "client_name": "Unverified fixture label"}
        status, _, body = self.request("/oauth/register", data=data)
        require(status == 201, "controlled client registration failed")
        client = json.loads(body)
        require(client["redirect_uris"] == [callback] and client["token_endpoint_auth_method"] == method
                and client["client_id"], "DCR did not preserve callback or method")
        if method != "none":
            require(type(client.get("client_secret_expires_at")) is int and client["client_secret_expires_at"] == 0,
                    "confidential registration omitted numeric zero secret expiry")
            self.h.secrets.append(client["client_secret"])
        else:
            require("client_secret" not in client, "public registration received a secret")
        return client

    def authorize(self, client, key, *, decision="allow", scope="mcp offline_access", denied=False):
        callback = client["redirect_uris"][0]
        state, verifier = secrets.token_urlsafe(32), secrets.token_urlsafe(48)
        challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
        self.h.secrets.extend((state, challenge, verifier))
        params = {"response_type": "code", "client_id": client["client_id"], "redirect_uri": callback, "state": state,
                  "resource": self.resource, "code_challenge": challenge, "code_challenge_method": "S256"}
        if scope:
            params["scope"] = scope
        status, headers, body = self.request("/oauth/authorize?" + urlencode(params))
        require(status == 200 and "no-store" in headers["Cache-Control"] and headers["Referrer-Policy"] == "no-referrer"
                and "frame-ancestors 'none'" in headers["Content-Security-Policy"], "consent page policy mismatch")
        parser = Consent()
        parser.feed(body.decode())
        cookie = SimpleCookie(headers["Set-Cookie"])["__Host-muse-consent"]
        require(cookie["secure"] and cookie["httponly"] and cookie["samesite"].lower() == "strict" and cookie["path"] == "/"
                and not cookie["domain"] and set(parser.fields) == {"csrf", "flow_id"}, "invalid consent binding")
        self.h.secrets.extend((cookie.value, parser.fields["csrf"]))
        start_request = headers["X-Request-Id"]
        status, headers, redirect_body = self.request("/oauth/authorize", headers={"Cookie": "__Host-muse-consent=" + cookie.value,
            "Origin": self.origin}, form={**parser.fields, "decision": decision, "key": key})
        require(status == 303 and headers["Location"].partition("?")[0] == callback and "no-store" in headers["Cache-Control"]
                and not redirect_body, "consent did not return a body-free redirect to the registered destination")
        # Parse Location as data only. In particular, never let a client send a GET to either vendor.
        query = parse_qs(urlsplit(headers["Location"]).query, keep_blank_values=True)
        require(query.get("iss") == [self.origin] and query.get("state") == [state] and
                (not key or key not in headers["Location"]), "callback binding mismatch")
        if denied:
            require(query.get("error") == ["access_denied"] and "code" not in query, "denial issued a code")
            return start_request, headers["X-Request-Id"], parser.fields["flow_id"]
        require(set(query) == {"code", "state", "iss"} and len(query["code"]) == 1, "unexpected authorization response")
        code = query["code"][0]
        self.h.secrets.append(code)
        return {"grant_type": "authorization_code", "code": code, "redirect_uri": callback,
                "resource": self.resource, "code_verifier": verifier}

    def submit(self, client, fields, *, endpoint="token", want=200):
        form = dict(fields)
        headers = {}
        method = client["token_endpoint_auth_method"]
        if method == "client_secret_basic":
            basic = base64.b64encode((client["client_id"] + ":" + client["client_secret"]).encode()).decode()
            self.h.secrets.append(basic)
            headers["Authorization"] = "Basic " + basic
        else:
            form["client_id"] = client["client_id"]
            if method == "client_secret_post":
                form["client_secret"] = client["client_secret"]
        status, headers, body = self.request("/oauth/" + endpoint, headers=headers, form=form)
        require(status == want, "unexpected response to " + endpoint + ": " + str(status))
        if endpoint == "revoke":
            return
        result = json.loads(body)
        if want != 200:
            require("error" in result and "access_token" not in result and "refresh_token" not in result,
                    "failed exchange disclosed tokens")
            return result["error"], headers["X-Request-Id"]
        require("no-store" in headers["Cache-Control"] and headers["Pragma"] == "no-cache"
                and result["token_type"].lower() == "bearer" and result["expires_in"] == 900
                and result["access_token"] != result["refresh_token"] and "client_secret" not in result,
                "unexpected token lifetime, type or caching policy")
        self.h.secrets.extend((result["access_token"], result["refresh_token"]))
        return result

    def connections(self):
        status, _, body = self.h.api(CONNECTIONS, self.session)
        require(status == 200, "cannot observe the connector grant")
        data = json.loads(body)
        require(data["endpoint"] == self.resource, "settings exposed the wrong endpoint")
        self.h.assert_private(body.decode())
        return {row["id"]: row for row in data["connections"]}

    def link(self, client, key, scope="mcp offline_access"):
        initial = self.connections()
        fields = self.authorize(client, key, scope=scope)
        with self.sibling():
            result = self.submit(client, fields)
        error, _ = self.submit(client, fields, want=400)
        require(error == "invalid_grant", "authorization code was not single-use")
        require(set(result["scope"].split()) == set((scope or "mcp").split()), "token changed authorized scope")
        rows = self.connections()
        identity, = rows.keys() - initial.keys()
        row = rows[identity]
        require(row["status"] == "active" and not row.get("last_used_at")
                and datetime.fromisoformat(row["idle_expires_at"]) - datetime.fromisoformat(row["linked_at"]) == timedelta(hours=720),
                "exchange did not start a fresh 720-hour idle interval")
        return identity, result

    def rotate(self, client, identity, tokens, explicit):
        before = self.connections()[identity]
        fields = self.refresh(tokens)
        if explicit:
            fields["resource"] = self.resource
        result = self.submit(client, fields)
        require(result["access_token"] != tokens["access_token"] and result["refresh_token"] != tokens["refresh_token"]
                and result["scope"] == tokens["scope"] and self.connections()[identity] == before,
                "rotation failed or moved the grant deadline")
        with self.sibling():
            self.denied(tokens["access_token"])
        return result

    @staticmethod
    def refresh(tokens):
        return {"grant_type": "refresh_token", "refresh_token": tokens["refresh_token"]}

    def evidence(self, request_id, *, status, method, expected):
        # Reconstruct what happened from safe exports and stdout alone.
        require(re.fullmatch(r"[0-9a-f]{32}", request_id), "missing OAuth request correlation")
        events = self.h.mcp_diagnostic("request_id", request_id, self.h.origin_url)
        stdout = self.h.logs(self.h.broker)
        self.h.assert_private(stdout)
        public = [json.loads(line) for line in stdout.splitlines() if line.startswith("{")]
        require(not any(e["msg"] == "oauth.exchange" for e in public), "DEBUG exchange escaped INFO filtering")
        require(all(e.get("request_id") == request_id for e in events), "export mixed request identities")

        def match(records, fields):
            rows = [e for e in records if e.get("request_id") == request_id and
                    all(e.get(key) == value for key, value in fields.items())]
            require(len(rows) == 1, "missing or ambiguous OAuth " + fields["msg"] + " evidence")
            return rows[0]

        exact = {**expected, "issuer": self.origin, "audience": self.resource}
        event, public_event = match(events, exact), match(public, exact)
        completed = {"msg": "request.completed", "status": status, "method": method, "level": "INFO"}
        match(events, completed)
        match(public, completed)
        details = match(events, {"msg": "oauth.exchange", "level": "DEBUG", "issuer": self.origin,
                                  "audience": self.resource, "method": method, "status": status,
                                  "response_capture": "credentials_omitted"})
        require(details.get("duration_ms", -1) >= 0, "protected exchange omitted timing")
        match(events, {"msg": "request.exchange", "method": method, "status": status, "response": "",
                       "response_capture": "credentials_omitted"})
        return event, public_event

    def denied_consent(self, client, key, *, decision, name, level, cause):
        started, completed, flow = self.authorize(client, key, decision=decision, denied=True)
        require(started != completed and re.fullmatch(r"[0-9a-f]{32}", flow), "missing consent flow correlation")
        fields = {"flow_id": flow, "operation_id": flow, "client_id": client["client_id"],
                  "destination": client["redirect_uris"][0], "scope": "mcp offline_access"}
        start = self.evidence(started, status=200, method="GET", expected={"msg": "oauth.consent_started",
            "level": "INFO", "phase": "authorize", "validation": "passed", "outcome": "pending", **fields})
        end = self.evidence(completed, status=303, method="POST", expected={"msg": name, "level": level,
            "phase": "consent", "cause": cause, "decision": decision, "outcome": "no_code", **fields})
        for requested, denied in zip(start, end):
            began = datetime.fromisoformat(requested["time"])
            deadline = datetime.fromisoformat(requested["deadline"])
            denied_at = datetime.fromisoformat(denied["time"])
            require(requested["deadline"] == denied["deadline"] and began <= denied_at < deadline
                    and timedelta(minutes=9) < deadline - began <= timedelta(minutes=10),
                    "consent logs did not reconstruct a timely no-code decision against the original ten-minute deadline")
        operation = self.h.mcp_diagnostic("operation_id", flow, self.h.origin_url)
        require({row["request_id"] for row in operation if row.get("operation_id") == flow and
                 row["msg"] in ("oauth.consent_started", name)} == {started, completed},
                "flow search did not locate both consent requests")

    def expired_and_failed(self, client):
        identity, pair = self.link(client, self.h.client)
        linked = self.connections()[identity]
        require(re.fullmatch(r"[0-9a-f]{32}", identity), "unexpected fixture grant ID")
        # The grant row is updated first; fail the subsequent digest insert so
        # rollback must also preserve the originally issued access token.
        self.h.reject_writes("controlled_rotation_failure", "aaa_oauth_refresh",
                             f"NEW.grant_id='{identity}' AND NEW.version > 1", operation="INSERT")
        try:
            error, failure = self.submit(client, self.refresh(pair), want=503)
            require(error == "temporarily_unavailable", "storage failure did not return an explicit service error")
        finally:
            self.h.sql("DROP TRIGGER controlled_rotation_failure;")
        self.evidence(failure, status=503, method="POST", expected={"msg": "oauth.failed", "level": "ERROR",
            "cause": "sqlite_error", "phase": "refresh_token", "client_id": client["client_id"], "grant_id": identity,
            "database_phase": "statement", "sqlite_code": "1811", "transaction_outcome": "rolled_back", "status": 503})
        with self.sibling():
            require({t["name"] for t in self.h.mcp_call(key=pair["access_token"])} == TOOLS,
                    "failed refresh invalidated the original access token on the sibling broker")
        require(self.connections()[identity] == linked, "failed refresh changed the observable grant")
        pair = self.rotate(client, identity, pair, explicit=False)
        shift = timedelta(hours=720)
        micros = shift // timedelta(microseconds=1)
        changed = self.h.sql(f"UPDATE aaa_oauth_grants SET linked_at=linked_at-{micros}, idle_expires_at=idle_expires_at-{micros} "
                             f"WHERE id='{identity}'; SELECT changes();")
        require(changed == "1", "fixture did not shift the idle interval")
        error, failure = self.submit(client, self.refresh(pair), want=400)
        require(error == "invalid_grant", "idle grant rotated")
        events = self.evidence(failure, status=400, method="POST", expected={"msg": "oauth.rejected", "level": "WARN",
            "cause": "idle_expired", "phase": "refresh_token", "outcome": "rejected", "grant_id": identity,
            "client_id": client["client_id"], "destination": client["redirect_uris"][0], "owner": linked["owner"],
            "scope": "mcp offline_access", "grant_version": 2})
        for event in events:
            issued = datetime.fromisoformat(event["linked_at"])
            idle_deadline = datetime.fromisoformat(event["idle_expires_at"])
            observed = datetime.fromisoformat(event["now"])
            require(not linked["last_used_at"] and event["last_used_at"] == "0001-01-01T00:00:00Z"
                    and issued == datetime.fromisoformat(linked["linked_at"]) - shift
                    and idle_deadline == datetime.fromisoformat(linked["idle_expires_at"]) - shift
                    and idle_deadline - issued == shift and observed >= idle_deadline,
                    "expiry logs do not explain the original idle interval or when it ended")
        with self.sibling():
            self.denied(pair["access_token"])
        require(self.connections()[identity]["status"] == "expired", "idle grant not projected as expired")
        self.h.add("oauth.log_only_failure_and_idle_expiry")

    def invalid_inputs(self, chat, google):
        status, _, _ = self.request("/oauth/register", data={"redirect_uris": [CHATGPT, GOOGLE + "r/fixture"]})
        require(status == 400, "mixed provider registration accepted")
        self.denied_consent(chat, "", decision="cancel", name="oauth.declined", level="INFO", cause="denied")
        self.denied_consent(chat, self.h.admin, decision="allow", name="oauth.rejected", level="WARN", cause="invalid_key")
        state, challenge = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
        self.h.secrets.extend((state, challenge))
        callback = google["redirect_uris"][0]
        params = {"response_type": "code", "client_id": google["client_id"], "redirect_uri": callback,
                  "state": state, "code_challenge": challenge, "code_challenge_method": "S256"}
        status, reply, _ = self.request("/oauth/authorize?" + urlencode(params))
        require(status == 303 and reply["Location"].partition("?")[0] == callback and
                parse_qs(urlsplit(reply["Location"]).query) == {"error": ["invalid_target"], "iss": [self.origin],
                                                               "state": [state]}, "missing audience was silently inferred")
        status, reply, _ = self.request("/oauth/authorize?" + urlencode({**params, "resource": self.resource,
                                                                         "redirect_uri": GOOGLE + "r/other"}))
        require(status == 400 and "Location" not in reply, "unregistered callback was followed")
        wrong = secrets.token_urlsafe(48)
        self.h.secrets.append(wrong)
        for key, value in (("code_verifier", wrong), ("resource", self.origin + "/v1"),
                           ("redirect_uri", GOOGLE + "a/fixture"), ("scope", "admin")):
            fields = self.authorize(chat, self.h.client)
            self.submit(chat, {**fields, key: value}, want=400)
        fields = self.authorize(chat, self.h.client)
        self.submit(chat, {k: v for k, v in fields.items() if k != "resource"}, want=400)
        duplicate = [*fields.items(), ("client_id", chat["client_id"]), ("resource", self.resource)]
        require(self.request("/oauth/token", form=duplicate)[0] == 400, "duplicate audience accepted")
        self.submit({**google, "client_secret": wrong}, self.authorize(google, self.h.client), want=401)
        require(not self.connections(), "invalid consent or exchange established a connection")
        # A fixed one-minute rate window can turn over once during the batch.
        for _ in range(2 * 24 + 1):
            status, reply, _ = self.request("/oauth/register", data={"redirect_uris": []})
            if status == 429:
                require(int(reply["Retry-After"]) > 0, "DCR throttle omitted retry guidance")
                break
            require(status == 400, "malformed registration was not rejected")
        else:
            raise AssertionError("no DCR throttle observed")

    def prepare(self):
        self.discovery()
        chat = self.register(CHATGPT, "none")
        google = self.register(GOOGLE + "r/fixture", "client_secret_basic")
        application = self.register(GOOGLE + "a/fixture", "client_secret_post")
        self.invalid_inputs(chat, google)
        self.expired_and_failed(chat)
        # Reconnect without registering the same client again, then exercise
        # the other two DCR profiles. Both Google fixtures explicitly supply
        # resource; this is not a claim about the live client's behavior.
        self.chat = chat
        self.identity, tokens = self.link(chat, self.h.client)
        self.tokens = self.rotate(chat, self.identity, tokens, explicit=True)
        self.access = self.tokens["access_token"]
        foreign_id, other = self.link(google, self.h.other_client, scope=None)
        self.foreign = self.rotate(google, foreign_id, other, explicit=False)["access_token"]
        peer_id, peer = self.link(application, self.h.client)
        self.peer = self.rotate(application, peer_id, peer, explicit=True)["access_token"]
        rows = self.connections()
        require(rows[self.identity]["owner"] == rows[peer_id]["owner"] == "fixture-client"
                and rows[foreign_id]["owner"] == "other-client", "model owner not preserved")
        for token, protocol in ((self.access, ""), (self.peer, "2025-11-25")):
            tools = self.h.mcp_call(key=token, protocol=protocol)
            require({t["name"] for t in tools} == TOOLS and all(
                t["_meta"]["securitySchemes"] == [{"type": "oauth2", "scopes": ["mcp"]}] for t in tools),
                "MCP security metadata missing on one or more tools")
        for route in ("/v1/models", "/api/v1/media/jobs/" + "a" * 32, "/api/v1/admin/status", CONNECTIONS):
            require(self.request(route, headers={"Authorization": "Bearer " + self.access})[0] == 401,
                    "MCP access token authorized a different API")
        self.denied(self.tokens["refresh_token"])
        bad = self.h.mcp_call("generate_wav", {"prompt": "fixture", "submission_id": secrets.token_hex(16),
                                               "timeout_seconds": 0}, key=self.access)
        require(bad.get("error") == "invalid_media_timeout" and self.connections() == rows,
                "listing, ping or rejected requests counted as use")
        self.h.add("oauth.controlled_connector_profiles", registrations=3, live_vendor=False)

    def accepted(self, name, args, *, sibling=False):
        before = self.connections()
        if sibling:
            with self.sibling():
                result = self.h.mcp_call(name, args, key=self.access)
        else:
            result = self.h.mcp_call(name, args, key=self.access)
        after = self.connections()
        row = after[self.identity]
        require("error" not in result and row.get("last_used_at") and
                datetime.fromisoformat(row["idle_expires_at"]) - datetime.fromisoformat(row["last_used_at"]) == timedelta(hours=720)
                and datetime.fromisoformat(row["idle_expires_at"]) > datetime.fromisoformat(before[self.identity]["idle_expires_at"])
                and all(after[k] == before[k] for k in before if k != self.identity),
                "accepted " + name + " did not move only its own connection deadline")
        return result

    def check_link(self, kind, identity, link, data):
        polled = self.accepted("download_" + kind, {"job_id": identity}, sibling=True)
        require(polled["download_url"] == link, "same-key connector could not retrieve the same link")
        rows = self.connections()
        wrong = self.h.mcp_call("download_" + kind, {"job_id": identity}, key=self.foreign)
        require(wrong.get("error") == "media_not_found", "cross-owner connector received a media link")
        status, _, body = self.request(urlsplit(link).path)
        require(status == 200 and body == data and self.connections() == rows,
                "download or denied polling changed a connection's timer")

    def disconnect(self, path):
        # Revoke one grant on the second broker. Previously admitted media
        # keeps its original lifetime; direct and same-owner access survive.
        with self.sibling():
            self.submit(self.chat, {"token": self.peer}, endpoint="revoke")
            self.submit(self.chat, {"token": self.tokens["refresh_token"]}, endpoint="revoke")
            self.submit(self.chat, {"token": "unknown"}, endpoint="revoke")
        self.denied(self.access)
        error, _ = self.submit(self.chat, self.refresh(self.tokens), want=400)
        require(error == "invalid_grant" and self.connections()[self.identity]["status"] == "revoked",
                "cross-broker revoke was not durable")
        require(self.request(path)[0] == 200 and len(self.h.mcp_call(key=self.peer)) == len(self.h.mcp_call()) == 5,
                "disconnect invalidated an artifact or another credential")
        for origin, container in ((self.h.origin_url, self.h.broker), (self.h.sibling_origin, self.h.sibling)):
            self.h.assert_private(self.h.logs(container))
            status, _, body = self.h.api("/api/v1/admin/diagnostics/export", self.h.admin, origin=origin)
            require(status == 200, "cannot inspect full protected capture")
            self.h.assert_private(body.decode())
            metadata, events = self.h.decode_export(body)
            require(metadata["complete"] and not metadata["omissions"] and
                    any(e["msg"] == "oauth.activity" and e["level"] == "INFO" and
                        e.get("grant_id") == self.identity for e in events), "committed activity evidence incomplete")
        self.h.assert_private(json.dumps(list(self.h.proxy.events)))
        self.h.assert_private(json.dumps(self.h.product_cases))
        self.h.add("oauth.five_tools_replay_and_disconnect")
