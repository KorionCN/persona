"""Unit tests for publish_node_release timeout validation, receipt parsing, and atomic writes."""
import hashlib
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import MagicMock, Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
with patch.dict(sys.modules, {"paramiko": Mock()}):
    import publish_node_release  # noqa: E402


class _FakeChannel:
    def shutdown_write(self):
        pass


class _FakeStdin:
    def __init__(self):
        self.channel = _FakeChannel()
        self.chunks = []

    def write(self, data):
        self.chunks.append(data)

    def flush(self):
        pass


class _FakeSFTP:
    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False

    def put(self, src, dst):
        pass


class _FakeClient:
    def __init__(self):
        self.exec_calls = []

    def open_sftp(self):
        return _FakeSFTP()

    def exec_command(self, interpreter, timeout=None):
        self.exec_calls.append((interpreter, timeout))
        return _FakeStdin(), MagicMock(), MagicMock()

    def close(self):
        pass


class PublishNodeReleaseTest(unittest.TestCase):
    def _run_main(self, tmp, cfg_extra, remote_output, receipt_rel="nested/receipt.json",
                  apply_flag=False, forbid_connect=False):
        root = Path(tmp)
        artifact_dir = root / "artifact"
        artifact_dir.mkdir(exist_ok=True)
        for name in ("latest.json", "manager-manifest.json", "node.tar.gz"):
            (artifact_dir / name).write_bytes(b"fixture")
        cfg = {
            "node_target": {
                "machine_id": "node-1",
                "machine_uid": "uid-1",
                "platform": "linux",
                "arch": "amd64",
            },
            "candidate": {"version": "v0.1.0", "build": 1},
            "remote_root": "/srv/persona",
            "activation_enabled": True,
        }
        cfg.update(cfg_extra)
        cfg_path = root / "publisher.json"
        raw = json.dumps(cfg).encode("utf-8")
        cfg_path.write_bytes(raw)
        cfg_sha = hashlib.sha256(raw).hexdigest()
        receipt_path = root / receipt_rel
        client = _FakeClient()
        argv = [
            "publish_node_release.py",
            "--config", str(cfg_path),
            "--artifact-dir", str(artifact_dir),
            "--source", "a" * 40,
            "--config-sha256", cfg_sha,
            "--run-id", "run-42",
            "--receipt", str(receipt_path),
        ]
        if apply_flag:
            argv.append("--apply")
        manifest = {"files": {"linux-amd64": {"name": "node.tar.gz"}}}
        connect_kwargs = (
            {"side_effect": AssertionError("must not connect with invalid timeout")}
            if forbid_connect
            else {"return_value": (client, None)}
        )
        with patch.object(sys, "argv", argv), \
                patch.object(publish_node_release, "validate_target", return_value=cfg["node_target"]), \
                patch.object(publish_node_release, "validated_artifact", return_value=manifest), \
                patch.object(publish_node_release, "validate_candidate"), \
                patch.object(publish_node_release, "remote_python", return_value="python3"), \
                patch.object(publish_node_release, "connect_publisher", **connect_kwargs) as connect, \
                patch.object(publish_node_release, "prepare_remote_staging"), \
                patch.object(publish_node_release, "validate_remote_upload", side_effect=lambda *a: a[-1]), \
                patch.object(publish_node_release, "collect_output", return_value=(remote_output, "", 0)):
            publish_node_release.main()
        return receipt_path, cfg_sha, client, connect

    def test_invalid_timeout_rejected_before_connecting(self):
        for bad_timeout in (0, -10, True, False, "900", float("nan"), float("inf")):
            with self.subTest(timeout=bad_timeout), tempfile.TemporaryDirectory() as tmp:
                with self.assertRaisesRegex(ValueError, "timeout"):
                    self._run_main(tmp, {"timeout": bad_timeout}, "", forbid_connect=True)

    def test_trailing_blank_lines_and_missing_receipt_parent_succeed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cfg = {
                "node_target": {
                    "machine_id": "node-1",
                    "machine_uid": "uid-1",
                    "platform": "linux",
                    "arch": "amd64",
                },
                "candidate": {"version": "v0.1.0", "build": 1},
                "remote_root": "/srv/persona",
                "activation_enabled": True,
                "timeout": 600,
            }
            raw = json.dumps(cfg).encode("utf-8")
            cfg_sha = hashlib.sha256(raw).hexdigest()
            receipt_obj = {
                "run_id": "run-42",
                "source": "a" * 40,
                "target_identity": cfg_sha,
                "machine_id": "node-1",
                "machine_uid": "uid-1",
                "phase": "confirmed",
            }
            remote_output = "progress log\n" + json.dumps(receipt_obj) + "\n   \n\n"
            receipt_path, _, client, _ = self._run_main(
                tmp, {"timeout": 600}, remote_output, receipt_rel="newdir/receipt.tmp", apply_flag=True,
            )
            self.assertEqual(client.exec_calls[0][1], 720)
            self.assertEqual(json.loads(receipt_path.read_text(encoding="utf-8")), receipt_obj)
            self.assertEqual([p.name for p in receipt_path.parent.iterdir()], ["receipt.tmp"])


if __name__ == "__main__":
    unittest.main()
