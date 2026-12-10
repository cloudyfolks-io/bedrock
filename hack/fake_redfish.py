#!/usr/bin/env python3
"""A one-system Redfish BMC for lab hosts that have no BMC (Dadehat VMs).

It serves what the Bedrock fencing uses: /redfish/v1/Systems, the system
with UUID, PowerState, EthernetInterfaces and the ComputerSystem.Reset
action. ForceOff runs --off-cmd; the power state comes from --state-cmd
(exit 0 = On, anything else = Off) or, without it, from the last reset.

Example, on the workstation that can stop the lab VM:

    hack/fake_redfish.py --listen 127.0.0.1:8000 --password secret \\
      --uuid "$(ssh e2e-2 cat /sys/class/dmi/id/product_uuid)" \\
      --off-cmd 'dh vm.stop e2e-2' \\
      --state-cmd 'timeout 5 ssh -o ConnectTimeout=3 e2e-2 true'

Lab use only: plain HTTP, basic auth, one system.
"""

import argparse
import base64
import json
import shlex
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SYSTEM = "/redfish/v1/Systems/1"


class State:
    def __init__(self, args):
        self.args = args
        self.lock = threading.Lock()
        self.power = "On"
        self.resets = []

    def power_state(self):
        if self.args.state_cmd:
            done = subprocess.run(shlex.split(self.args.state_cmd), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
            return "On" if done.returncode == 0 else "Off"
        with self.lock:
            return self.power

    def reset(self, kind):
        with self.lock:
            self.resets.append(kind)
        if kind == "ForceOff":
            if self.args.off_cmd:
                done = subprocess.run(shlex.split(self.args.off_cmd), check=False)
                if done.returncode != 0:
                    return False
            with self.lock:
                self.power = "Off"
        elif kind == "On":
            if self.args.on_cmd:
                subprocess.run(shlex.split(self.args.on_cmd), check=False)
            with self.lock:
                self.power = "On"
        return True


def handler_for(state):
    expected = "Basic " + base64.b64encode(f"{state.args.user}:{state.args.password}".encode()).decode()

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            sys.stderr.write("fake-redfish: " + (fmt % args) + "\n")

        def reply(self, code, body=None):
            raw = json.dumps(body).encode() if body is not None else b""
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def authorized(self):
            if self.headers.get("Authorization") == expected:
                return True
            self.reply(401, {"error": "unauthorized"})
            return False

        def do_GET(self):
            if not self.authorized():
                return
            path = self.path.rstrip("/")
            if path == "/redfish/v1/Systems":
                self.reply(200, {"Members": [{"@odata.id": SYSTEM}], "Members@odata.count": 1})
            elif path == SYSTEM:
                self.reply(200, {
                    "@odata.id": SYSTEM, "Id": "1", "UUID": state.args.uuid, "PowerState": state.power_state(),
                    "EthernetInterfaces": {"@odata.id": SYSTEM + "/EthernetInterfaces"},
                    "Actions": {"#ComputerSystem.Reset": {"target": SYSTEM + "/Actions/ComputerSystem.Reset", "ResetType@Redfish.AllowableValues": ["On", "ForceOff"]}},
                })
            elif path == SYSTEM + "/EthernetInterfaces":
                self.reply(200, {"Members": [{"@odata.id": f"{SYSTEM}/EthernetInterfaces/{i}"} for i in range(len(state.args.mac))]})
            elif path.startswith(SYSTEM + "/EthernetInterfaces/"):
                index = path.rsplit("/", 1)[1]
                if not index.isdigit() or int(index) >= len(state.args.mac):
                    self.reply(404, {"error": "not found"})
                    return
                self.reply(200, {"Id": index, "MACAddress": state.args.mac[int(index)]})
            else:
                self.reply(404, {"error": "not found"})

        def do_POST(self):
            if not self.authorized():
                return
            if self.path.rstrip("/") != SYSTEM + "/Actions/ComputerSystem.Reset":
                self.reply(404, {"error": "not found"})
                return
            length = int(self.headers.get("Content-Length") or 0)
            try:
                kind = json.loads(self.rfile.read(length) or b"{}").get("ResetType")
            except ValueError:
                kind = None
            if kind not in ("On", "ForceOff"):
                self.reply(400, {"error": "ResetType must be On or ForceOff"})
                return
            self.reply(204 if state.reset(kind) else 500)

    return Handler


def parse(argv):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--listen", default="127.0.0.1:8000")
    parser.add_argument("--user", default="admin")
    parser.add_argument("--password", required=True)
    parser.add_argument("--uuid", default="", help="SMBIOS UUID of the host (/sys/class/dmi/id/product_uuid)")
    parser.add_argument("--mac", action="append", default=[], help="a MAC address of the host; repeat")
    parser.add_argument("--off-cmd", default="", help="command that powers the host off")
    parser.add_argument("--on-cmd", default="", help="command that powers the host on")
    parser.add_argument("--state-cmd", default="", help="command that exits 0 while the host is on")
    return parser.parse_args(argv)


def serve(args):
    host, port = args.listen.rsplit(":", 1)
    server = ThreadingHTTPServer((host, int(port)), handler_for(State(args)))
    return server


if __name__ == "__main__":
    serve(parse(sys.argv[1:])).serve_forever()
