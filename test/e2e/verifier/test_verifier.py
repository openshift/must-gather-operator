"""Focused tests for the independent SFTP verifier."""

import base64
from concurrent.futures import ThreadPoolExecutor
from contextlib import redirect_stderr, redirect_stdout
import gzip
import hashlib
import importlib.util
import io
import json
from pathlib import Path
from secrets import token_hex
import socket
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch
from urllib.parse import quote


SPEC = importlib.util.spec_from_file_location("sftp_verify", Path(__file__).with_name("sftp-verify.py"))
verifier = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = verifier
SPEC.loader.exec_module(verifier)


class TransportTest(unittest.TestCase):
    def test_proxy_selection_and_exclusions(self):
        # Generate synthetic userinfo for this offline parser fixture.
        username = f"fixture-{token_hex(6)}@example.test"
        password = f"fixture-{token_hex(8)}:%20"
        env = {
            "HTTPS_PROXY": f"https://{quote(username, safe='')}:{quote(password, safe='')}@proxy.fixture.test",
            "https_proxy": "http://wrong.fixture.test",
            "HTTP_PROXY": "ignored.fixture.test",
            "NO_PROXY": ".internal.test:2222,192.0.2.0/24,2001:db8::/32",
        }
        expected = verifier.Proxy("https", "proxy.fixture.test", 3129, (username, password))
        self.assertEqual(verifier.proxy_from_env("sftp.fixture.test", 22, env), expected)
        self.assertEqual(verifier.proxy_from_env("sftp.internal.test", 22, env), expected)
        self.assertEqual(verifier.proxy_from_env("internal.test", 2222, env), expected)
        for host, port in (
            ("sftp.internal.test", 2222), ("192.0.2.2", 22), ("2001:db8::2", 22),
            ("localhost", 22), ("127.0.0.2", 22), ("::1", 22),
        ):
            with self.subTest(host=host):
                self.assertIsNone(verifier.proxy_from_env(host, port, env))
        with self.assertRaisesRegex(verifier.VerificationError, "invalid proxy configuration"):
            verifier.proxy_from_env("sftp.fixture.test", 22, {"HTTPS_PROXY": "socks5://proxy.fixture.test"})

    def test_proxy_userinfo_accepts_literal_sub_delimiters_and_checks_escapes(self):
        username = f"fixture!{token_hex(6)}"
        password = f"fixture-{token_hex(8)}:%20"
        encoded_user = quote(username, safe="!")
        encoded_password = quote(password, safe="")
        url = f"http://{encoded_user}:{encoded_password}@proxy.fixture.test:3128"
        proxy = verifier.proxy_from_env("sftp.fixture.test", 22, {"HTTPS_PROXY": url})
        self.assertEqual(proxy.credentials, (username, password))
        self.assertEqual(
            verifier.proxy_auth(['Basic realm="fixture"'], proxy.credentials, "sftp.fixture.test:22", strict=True),
            "Basic " + base64.b64encode(f"{username}:{password}".encode()).decode(),
        )
        for malformed in ("user:%XZ", "user:p%0a", "user:p:extra", "user@extra:p"):
            with self.subTest(userinfo=malformed):
                with self.assertRaises(verifier.VerificationError):
                    verifier.proxy_from_env(
                        "sftp.fixture.test", 22, {"HTTPS_PROXY": "http://{}@proxy.fixture.test".format(malformed)},
                    )

    def test_strict_digest_prefers_sha256_and_uses_connect_authority(self):
        headers = [
            'Basic realm="fallback", Digest realm="test", nonce="m", algorithm=MD5, qop="auth"',
            'Digest\trealm="a,b", nonce="n", algorithm=SHA-256, qop="auth-int,auth"',
        ]
        credentials = ("user", "password")
        target = "sftp.fixture.test:2222"
        with patch.object(verifier.secrets, "token_hex", return_value="nonce"):
            authorization = verifier.proxy_auth(headers, credentials, target, strict=True)
        ha1 = hashlib.sha256(b"user:a,b:password").hexdigest()
        ha2 = hashlib.sha256(("CONNECT:" + target).encode()).hexdigest()
        response = hashlib.sha256("{}:n:00000001:nonce:auth:{}".format(ha1, ha2).encode()).hexdigest()
        self.assertTrue(authorization.startswith("Digest "))
        self.assertIn('uri="{}"'.format(target), authorization)
        self.assertIn('response="{}"'.format(response), authorization)
        self.assertIn("algorithm=SHA-256", authorization)
        with self.assertRaisesRegex(verifier.VerificationError, "no permitted Digest"):
            verifier.proxy_auth(headers[:1], credentials, target, strict=True)
        digest = verifier.proxy_auth(headers[:1], credentials, target, strict=False)
        self.assertTrue(digest.startswith("Digest "))
        self.assertIn("algorithm=MD5", digest)
        self.assertEqual(
            verifier.proxy_auth(['Basic realm="fixture"'], credentials, target, strict=True),
            "Basic " + base64.b64encode(b"user:password").decode(),
        )

    def test_connect_retries_only_a_proxy_challenge(self):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
            listener.bind(("127.0.0.1", 0))
            listener.listen()
            listener.settimeout(3)
            proxy = verifier.Proxy("http", "127.0.0.1", listener.getsockname()[1], ("user", "password"))
            target = "sftp.fixture.test:2222"

            def respond(*responses):
                requests = []
                for response in responses:
                    client, _ = listener.accept()
                    with client, client.makefile("rb") as request:
                        client.settimeout(3)
                        headers = []
                        while (line := request.readline()) and line != b"\r\n":
                            headers.append(line)
                        requests.append(b"".join(headers))
                        client.sendall(response)
                return requests

            with ThreadPoolExecutor(max_workers=1) as pool:
                challenge = (
                    b'HTTP/1.1 407 Proxy Authentication Required\r\n'
                    b'Proxy-Authenticate: Basic realm="test"\r\n\r\n'
                )
                replay = pool.submit(respond, challenge, b"HTTP/1.1 200 Established\r\n\r\nSSH-banner")
                with verifier.open_proxy_tunnel(proxy, target, None, strict=True) as stream:
                    self.assertEqual(stream.recv(128), b"SSH-banner")
                anonymous, authenticated = replay.result()
                self.assertTrue(anonymous.startswith(b"CONNECT sftp.fixture.test:2222 HTTP/1.1\r\n"))
                self.assertNotIn(b"Proxy-Authorization:", anonymous)
                self.assertIn(b"Proxy-Authorization: Basic dXNlcjpwYXNzd29yZA==\r\n", authenticated)
                denial = pool.submit(respond, b"HTTP/1.1 403 Forbidden\r\n\r\n")
                with self.assertRaisesRegex(verifier.VerificationError, "HTTP status 403"):
                    verifier.open_proxy_tunnel(proxy, target, None, strict=True)
                (request,) = denial.result()
                self.assertNotIn(b"Proxy-Authorization:", request)

    def test_curl_uses_exact_escaped_path_and_hides_credentials(self):
        env = {
            "SFTP_HOST": "sftp.fixture.test:2222",
            "SFTP_REMOTE_PATH": "one dir/archive+1.tar.gz",
            "SFTP_USERNAME": "sshuser",
            "SFTP_PASSWORD": 'ssh"password\\test',
            "HTTPS_PROXY": "http://unreachable.fixture.test",
            "NO_PROXY": "sftp.fixture.test",
        }
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            with patch.object(verifier.subprocess, "run", return_value=subprocess.CompletedProcess([], 0)) as run:
                self.assertEqual(verifier.download(env, directory, 100), directory / "archive.tar.gz")
                run.assert_called_once()
                request = run.call_args
                self.assertIn('sftp://sftp.fixture.test:2222/~/one%20dir/archive%2B1.tar.gz"', request.kwargs["input"])
                self.assertNotIn(env["SFTP_PASSWORD"], request.args[0])
                self.assertNotIn("HTTPS_PROXY", request.kwargs["env"])


class ArchiveTest(unittest.TestCase):
    member = "must-gather/fixture"
    content = b"current fixture\n"

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.filename = Path(self.directory.name) / "archive.tar.gz"
        self.env = {
            "SFTP_EXPECTED_MEMBER": self.member,
            "SFTP_EXPECTED_CONTENT": self.content.decode(),
        }

    def make_archive(self, *members):
        with tarfile.open(self.filename, "w:gz") as archive:
            for name, content in members:
                entry = tarfile.TarInfo(name)
                entry.size = len(content)
                archive.addfile(entry, io.BytesIO(content))

    def verify(self):
        return verifier.verify_archive(self.filename, verifier.expected_from_env(self.env))

    def test_exact_member_size_contents_and_digest(self):
        self.make_archive(("./" + self.member, self.content), ("nested/" + self.member, b"other"))
        self.env["SFTP_EXPECTED_SIZE"] = str(self.filename.stat().st_size)
        self.env["SFTP_EXPECTED_SHA256"] = hashlib.sha256(self.filename.read_bytes()).hexdigest()
        self.assertEqual(self.verify(), {
            "bytes": int(self.env["SFTP_EXPECTED_SIZE"]), "member": self.member,
            "sha256": self.env["SFTP_EXPECTED_SHA256"],
        })
        self.env["SFTP_EXPECTED_SHA256"] = "f" * 64
        with self.assertRaisesRegex(verifier.VerificationError, "digest check failed"):
            self.verify()

    def test_rejects_wrong_path_stale_contents_and_ambiguous_member(self):
        for archive_members, reason in (
            ((("wrong-root/fixture", self.content),), "member is missing"),
            (((self.member, b"outdated fixture\n"),), "member metadata differs"),
            (((self.member, b"outdate fixture\n"),), "member contents differ"),
            (((self.member, self.content), ("./" + self.member, self.content)), "member metadata differs"),
        ):
            with self.subTest(reason=reason):
                self.make_archive(*archive_members)
                with self.assertRaisesRegex(verifier.VerificationError, reason):
                    self.verify()

    def test_rejects_corrupt_or_partial_compression_and_missing_tar_end(self):
        self.make_archive((self.member, self.content))
        original = self.filename.read_bytes()
        for corrupted in (b"not a gzip archive", original[:-4], gzip.compress(gzip.decompress(original)[:1024])):
            with self.subTest(length=len(corrupted)):
                self.filename.write_bytes(corrupted)
                with self.assertRaisesRegex(verifier.VerificationError, "integrity check failed"):
                    self.verify()

    def test_logs_distinguish_bad_archive_from_download_failure(self):
        self.make_archive((self.member, self.content))
        with patch.dict(verifier.os.environ, self.env, clear=True):
            with patch.object(verifier, "download", return_value=self.filename):
                with redirect_stdout(io.StringIO()) as stdout:
                    self.assertEqual(verifier.main(), 0)
                self.assertEqual(json.loads(stdout.getvalue())["member"], self.member)
                self.filename.write_bytes(b"partial")
                with redirect_stderr(io.StringIO()) as stderr:
                    self.assertEqual(verifier.main(), 1)
                self.assertTrue(stderr.getvalue().startswith("archive verification failed:"))
            with patch.object(verifier, "download", side_effect=verifier.VerificationError("SFTP download failed")):
                with redirect_stderr(io.StringIO()) as stderr:
                    self.assertEqual(verifier.main(), 1)
                self.assertTrue(stderr.getvalue().startswith("SFTP verification failed:"))


if __name__ == "__main__":
    unittest.main()
