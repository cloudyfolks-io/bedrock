import base64
import json
import threading
import unittest
import urllib.error
import urllib.request

from fake_redfish import parse, serve


class FakeRedfishTest(unittest.TestCase):
    def start(self, *extra):
        args = parse(["--listen", "127.0.0.1:0", "--password", "pw", "--uuid", "u-1", "--mac", "aa:bb:cc:dd:ee:ff", *extra])
        server = serve(args)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return f"http://127.0.0.1:{server.server_address[1]}"

    def call(self, base, path, body=None, password="pw"):
        request = urllib.request.Request(base + path, method="POST" if body is not None else "GET",
                                         data=json.dumps(body).encode() if body is not None else None)
        request.add_header("Authorization", "Basic " + base64.b64encode(f"admin:{password}".encode()).decode())
        with urllib.request.urlopen(request, timeout=5) as response:
            raw = response.read()
            return response.status, json.loads(raw) if raw else None

    def test_system_power_off_and_identity(self):
        base = self.start()
        _, systems = self.call(base, "/redfish/v1/Systems")
        path = systems["Members"][0]["@odata.id"]
        _, system = self.call(base, path)
        self.assertEqual((system["UUID"], system["PowerState"]), ("u-1", "On"))
        _, nics = self.call(base, system["EthernetInterfaces"]["@odata.id"])
        _, nic = self.call(base, nics["Members"][0]["@odata.id"])
        self.assertEqual(nic["MACAddress"], "aa:bb:cc:dd:ee:ff")
        status, _ = self.call(base, system["Actions"]["#ComputerSystem.Reset"]["target"], {"ResetType": "ForceOff"})
        self.assertEqual(status, 204)
        self.assertEqual(self.call(base, path)[1]["PowerState"], "Off")

    def test_state_and_off_commands(self):
        base = self.start("--state-cmd", "false", "--off-cmd", "true")
        self.assertEqual(self.call(base, "/redfish/v1/Systems/1")[1]["PowerState"], "Off")
        base = self.start("--off-cmd", "false")
        with self.assertRaises(urllib.error.HTTPError) as failed:
            self.call(base, "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", {"ResetType": "ForceOff"})
        self.assertEqual(failed.exception.code, 500)
        self.assertEqual(self.call(base, "/redfish/v1/Systems/1")[1]["PowerState"], "On")

    def test_auth(self):
        base = self.start()
        with self.assertRaises(urllib.error.HTTPError) as failed:
            self.call(base, "/redfish/v1/Systems", password="bad")
        self.assertEqual(failed.exception.code, 401)


if __name__ == "__main__":
    unittest.main()
