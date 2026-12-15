"""Pair a disposable verify_m2 gateway with its local Mosquitto over both transports."""
import base64
import hashlib
import http.client
import http.server
import json
import ssl
import threading
from urllib.parse import urlsplit

from verify_m1 import check, until


V2_SCHEME = bytes.fromhex("6d6f7465").decode("ascii")


def decode_ticket(ticket):
    code = ticket["connection_code"]
    check(ticket["qr_text"] == V2_SCHEME + "://pair?mode=lan&code=" + code, "unexpected LAN invitation")
    data = json.loads(base64.urlsafe_b64decode(code + "=" * (-len(code) % 4)))
    check(set(data) == {"v", "mode", "machine_name", "address", "expires_at", "cert_sha256", "claim_token"}
          and data["v"] == 1 and data["mode"] == "lan", "unexpected ticket fields")
    return data


def claim(ticket, path, body):
    target = urlsplit(ticket["address"])
    check(target.scheme == "https" and not target.path, "claim endpoint requires TLS")
    # The one-session leaf certificate is self-signed. Authenticate the exact DER
    # fingerprint from the invitation before writing any request or secret.
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_3
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    conn = http.client.HTTPSConnection(target.hostname, target.port, context=ctx, timeout=6)
    try:
        conn.connect()
        leaf = conn.sock.getpeercert(binary_form=True)
        check(hashlib.sha256(leaf).hexdigest() == ticket["cert_sha256"], "claim certificate mismatch")
        conn.request("POST", path, json.dumps(body).encode(), {"Content-Type": "application/json"})
        with conn.getresponse() as reply:
            reply.read(1024)
            return reply.status
    finally:
        conn.close()


def verify(run):
    """Caller owns the running, initially unbound gateway, logged-in browser and cleanup."""
    run.begin("native_lan_and_relay_pairing")
    credentials = run.private("mqtt")
    mqtt = {"scheme": "mqtt", "host": "127.0.0.1", "port": run.broker, "bridgeId": "m25fixture",
            "topicRoot": "seenzus-gateway-test/m25", "username": credentials["username"], "password": credentials["password"]}
    check(not run.cli("connector", "status")["bound"], "pairing test requires an unbound fixture connector")
    if not run.web_proof:
        run.web("login", {"token": run.private("daemon")["admin"]})
    def cli_pair(operation, *args, want=0):
        return run.cli("connector", "bind", "seenzus", "--mode", "lan", "--operation", operation, *args, want=want)

    with run.stdio() as rpc:
        run.initialize(rpc)
        def pair(**args):
            return run.tool(rpc, "configure_connector", {"action": "bind", **args})

        first = decode_ticket(pair(mode="lan", machine_name="seenzus-gateway Fixture"))
        active = decode_ticket(pair(mode="lan"))
        check(active["machine_name"] == "seenzus-gateway Fixture" and active["claim_token"] != first["claim_token"],
              "regeneration reused a token or lost the machine name")
        check(claim(active, "/mcp", {}) == 404, "claim listener exposed another API")
        body = {"environment":"custom", "source":{"id":"fixture","name":"Local fixture","type":"test"},
                "mqtt": mqtt, "claim_token":first["claim_token"]}
        check(claim(active, "/api/pair/claim", body) == 403, "superseded claim token accepted")
        body["claim_token"] = active["claim_token"]
        check(claim(active, "/api/pair/claim", body) == 202, "MCP claim did not wait for the operator")
        check(not run.cli("connector", "status")["bound"], "MCP claim bound without an operator")
        review = cli_pair("inspect")
        check(review["status"] == "approval_required" and review["bridge_id"] == mqtt["bridgeId"]
              and review["broker"] == f"mqtt://127.0.0.1:{run.broker}"
              and review["topic_root"] == mqtt["topicRoot"], "CLI did not identify the proposed binding")
        check("approval_id" not in pair(mode="lan", operation="poll"), "MCP obtained a review capability")
        run.tool(rpc, "configure_connector", {"action":"bind","mode":"lan","operation":"approve"},error=True)
        cli_pair("approve", want=2)
        cli_pair("approve", "--approval-id", review["approval_id"])
        try:
            replay_status = claim(active, "/api/pair/claim", body)
        except (OSError, http.client.HTTPException):
            replay_status = 410
        check(replay_status in (403, 404, 409, 410), "claim token remained usable")
        until(lambda: run.cli("connector","status")["connected"], "LAN pair did not connect to real local broker", 30)
        check(pair(mode="lan",operation="poll")["status"]=="bound","bound LAN status is unavailable")
        run.cli("connector", "unbind")

    # A live external Agent can only nominate a LAN peer. A revocation
    # invalidates its pending proposal even after a human loaded the review.
    agent = run.web("tokens", {"action":"issue", "scope":"admin", "name":"temporary pair issuer"})
    run.secret.add(agent["token"].encode())
    external = lambda msg: run.rpc(agent["token"], msg)
    run.initialize(external)
    issued = decode_ticket(run.tool(external,"configure_connector", {"action":"bind","mode":"lan"}))
    body["claim_token"]=issued["claim_token"]
    check(claim(issued,"/api/pair/claim",body)==202, "external proposal was not pending")
    old_review=cli_pair("inspect")
    run.web("tokens",{"action":"revoke","id":agent["id"]})
    cli_pair("approve","--approval-id",old_review["approval_id"],want=2)
    check(not run.cli("connector","status")["bound"],"revoked Agent established a binding")

    def web_lan(operation, status=200, **args):
        return run.web("command", {"group": "connector", "action": "bind",
                       "args": {"kind": "seenzus", "mode": "lan", "operation": operation, **args}}, status=status)

    old_panel = web_lan("start")
    operator_ticket = cli_pair("start")
    check(old_panel["invitation_id"] != operator_ticket["invitation_id"], "CLI did not replace the invitation")
    web_lan("cancel", status=403, invitation_id=old_panel["invitation_id"])
    operator = decode_ticket(operator_ticket)
    view = run.web("command", {"group":"connector","action":"bind","args":{"kind":"seenzus","mode":"lan","operation":"open"}})
    check(view["status"]=="waiting" and not view.get("connection_code"),"panel replaced the CLI invitation")
    body["claim_token"]=operator["claim_token"]
    check(claim(operator,"/api/pair/claim",body)==200,"operator invitation did not bind")
    until(lambda:run.cli("connector","status")["connected"], "operator LAN did not connect",30)
    run.cli("connector","unbind")
    started = threading.Event()
    approved = threading.Event()
    class Relay(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass
        def reply(self, obj):
            data=json.dumps(obj).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        def do_POST(self):
            if self.path != "/api/integrations/ha/web-pairing/session":
                self.send_error(404)
                return
            body=json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            if body["bridgeName"]!="seenzus-gateway Fixture" or body["redirectUri"]!=V2_SCHEME + "://pair/callback":
                self.send_error(400)
                return
            started.set()
            self.reply({"sessionId":"fixture","pairingPageUrl":origin+"/approve"})
        def do_GET(self):
            if self.path!="/api/integrations/ha/web-pairing/session/fixture":
                self.send_error(404)
                return
            self.reply({"sessionId":"fixture","bound":True,"mqtt":mqtt,"sourceId":"fixture"}
                       if approved.is_set() else {"sessionId":"fixture","bound":False})

    with http.server.ThreadingHTTPServer(("127.0.0.1",0),Relay) as stub:
        origin="http://127.0.0.1:"+str(stub.server_port)
        worker=threading.Thread(target=stub.serve_forever,daemon=True)
        worker.start()
        try:
            # Both the local-master stdio bridge and an issued external HTTP
            # token must send the human to the gateway without contacting this origin.
            check_agent=run.web("tokens",{"action":"issue","scope":"admin","name":"custom relay fixture"})
            run.secret.add(check_agent["token"].encode())
            try:
                with run.stdio() as local:
                    for remote in (local,lambda msg:run.rpc(check_agent["token"],msg)):
                        run.initialize(remote)
                        handoff=run.tool(remote,"configure_connector",{"action":"bind","mode":"relay",
                                         "environment":"custom","api_base":origin+"/api"})
                        check(handoff["auth_url"]==run.origin+"/auth/"+handoff["session_id"]
                              and not started.is_set(),"custom relay skipped operator authorization")
            finally:
                run.web("tokens",{"action":"revoke","id":check_agent["id"]})
            relay=run.cli("connector","bind","seenzus","--mode","relay","--environment","custom","--api-base",origin+"/api")
            check(started.is_set() and relay["authorization_url"]==origin+"/approve"
                  and relay["connection_code"]==relay["qr_text"]==relay["authorization_url"],"relay invitation mismatch")
            approved.set()
            until(lambda:run.cli("connector","status")["connected"],"relay did not complete independently",30)
            check(run.cli("connector","status")["environment"]=="custom","relay environment mismatch")
            run.cli("connector","unbind")
        finally:
            stub.shutdown()
            worker.join(5)
    run.record(lan_tls_pinned=True, claim_only_listener=True, regenerated=True, one_shot=True,
               real_mqtt_connected_both_modes=True, cloud="loopback fixture", final_unbound=True,
               operator_lan_direct=True, mcp_lan_operator_review=True, agent_revocation=True,
               custom_relay_independent_operator_both_transports=True, panel_preserved_cli_invitation=True)
