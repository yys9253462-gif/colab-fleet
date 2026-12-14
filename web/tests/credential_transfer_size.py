"""通过隔离演练面板验证账号包能原样往返，超出限制时在导出前明确拒绝。"""
import base64
import json
import sys
import unittest
import urllib.error
import urllib.request
from browser_simulation import simulation


def post(origin, headers, path, body):
    req = urllib.request.Request(origin + "/api/accounts/credentials/" + path,
                                 data=json.dumps(body, separators=(",", ":")).encode(),
                                 headers={**headers, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=120) as resp:
            return resp.status, json.load(resp)
    except urllib.error.HTTPError as exc:
        with exc:
            return exc.code, {}


def run(binary):
    with simulation(binary) as (origin, _, _, _, headers, _):
        sample = base64.b64encode(b"X" * (4 * 1024 * 1024)).decode("ascii")
        for i in range(12):
            acc = {"alias": f"样本{i}", "tier": "free", "role": "compute",
                   "email": f"sample{i}@example.invalid", "status": "active",
                   "cli_files": {".local/share/python_keyring/keyring_pass.cfg": sample}}
            payload = {"format": "colab-fleet-accounts", "version": 1, "payload": {"accounts": [acc]}}
            status, data = post(origin, headers, "import", {"bundle": json.dumps(payload)})
            assert status == 200 and data["created"] == 1
            if i == 10:
                status, data = post(origin, headers, "export", {})
                assert status == 200
                bundle = data["bundle"]
                assert 60_000_000 < len(bundle.encode()) <= 60 * 1024 * 1024
        oversize, _ = post(origin, headers, "export", {})
    with simulation(binary) as (origin, _, _, _, headers, _):
        status, data = post(origin, headers, "import", {"bundle": bundle})
        print("文件字节数", len(bundle.encode()), "导入状态", status, "新建", data.get("created"), "超大包导出状态", oversize)
        assert status == 200 and data["created"] == 11 and data["failed"] == 0
        assert oversize == 400


class CredentialTransferSizeTest(unittest.TestCase):
    def test_account_bundle_roundtrip_and_oversize_rejection(self):
        run(BINARY)


if __name__ == "__main__":
    BINARY = sys.argv.pop(1)
    unittest.main()
