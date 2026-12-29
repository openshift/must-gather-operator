#!/usr/bin/python3
"""Download and validate one exact archive in the controlled SFTP fixture."""

import base64
from contextlib import contextmanager
from dataclasses import dataclass
import gzip
import hashlib
import hmac
import http.client
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import select
import socket
import ssl
import subprocess
import sys
import tarfile
import tempfile
import threading
from urllib.parse import quote, unquote, urlsplit
from urllib.request import parse_http_list


class VerificationError(Exception):
    """A sanitized error suitable for the verifier Pod log."""


@dataclass(frozen=True)
class Proxy:
    scheme: str
    host: str
    port: int
    credentials: tuple = ()


@dataclass(frozen=True)
class ExpectedArchive:
    member: str
    content: bytes
    sha256: str
    size: int
    max_bytes: int


def clean_setting(value):
    if any(ord(char) < 32 or ord(char) == 127 for char in value):
        raise VerificationError("input contains a control character")
    return value


def host_port(value, default_port):
    clean_setting(value)
    try:
        address = ipaddress.ip_address(value)
        return str(address), default_port
    except ValueError:
        pass
    try:
        parsed = urlsplit("//" + value)
        host = parsed.hostname
        port = parsed.port if parsed.port is not None else default_port
        if not host or parsed.username is not None or any((parsed.path, parsed.query, parsed.fragment)):
            raise ValueError
        if not 0 < port <= 65535 or value.endswith(":"):
            raise ValueError
        if ":" in host:
            if not value.startswith("["):
                raise ValueError
            host = str(ipaddress.IPv6Address(host))
        else:
            host = host.encode("idna").decode("ascii").lower()
            if host == "." or not re.fullmatch(r"[a-z0-9._-]+", host):
                raise ValueError
        return host, port
    except (ValueError, UnicodeError):
        raise VerificationError("invalid endpoint host or port") from None


def authority(host, port):
    # The percent escape keeps IPv6 interface scopes intact in curl URLs.
    return "[{}]:{}".format(host.replace("%", "%25"), port) if ":" in host else "{}:{}".format(host, port)


def bypass_proxy(host, port, exclusions):
    address = None
    try:
        address = ipaddress.ip_address(host)
    except ValueError:
        pass
    if host == "localhost" or (address is not None and address.is_loopback):
        return True
    for token in exclusions.split(","):
        token = token.strip().lower()
        if token == "*":
            return True
        if "/" in token:
            try:
                if address is not None and address in ipaddress.ip_network(token, strict=False):
                    return True
            except ValueError:
                pass
            continue
        if not token:
            continue
        suffix_only = token.startswith((".", "*."))
        token = token.removeprefix("*").removeprefix(".")
        try:
            candidate, candidate_port = host_port(token, port)
        except VerificationError:
            continue
        if candidate_port != port:
            continue
        if (not suffix_only and host == candidate) or (
            address is None and host.endswith("." + candidate)
        ):
            return True
    return False


def proxy_from_env(host, port, env):
    preferred = lambda key: env.get(key) or env.get(key.lower(), "")
    raw = preferred("HTTPS_PROXY") or preferred("HTTP_PROXY")
    if not raw or bypass_proxy(host, port, preferred("NO_PROXY")):
        return None
    clean_setting(raw)
    if "://" not in raw:
        raw = "http://" + raw
    try:
        parsed = urlsplit(raw)
        defaults = {"http": 3128, "https": 3129}
        if parsed.scheme not in defaults or parsed.path not in ("", "/") or parsed.query or parsed.fragment:
            raise ValueError
        userinfo, separator, endpoint = parsed.netloc.rpartition("@")
        host, port = host_port(endpoint, defaults[parsed.scheme])
        credentials = ()
        if separator:
            encoded = userinfo.partition(":")
            component = r"(?:[-a-zA-Z0-9._~!$&'()*+,;=]|%[a-fA-F0-9]{2})*"
            if not all(re.fullmatch(component, field) for field in encoded[::2]):
                raise ValueError
            credentials = tuple(clean_setting(unquote(field, errors="strict")) for field in encoded[::2])
        return Proxy(parsed.scheme, host, port, credentials)
    except (ValueError, UnicodeError):
        raise VerificationError("invalid proxy configuration") from None


def auth_offers(headers):
    offers = []
    for header in headers:
        offer = None
        for field in parse_http_list(header):
            part = field.strip()
            first, _, rest = part.replace("\t", " ", 1).partition(" ")
            if "=" not in first and not rest.lstrip().startswith("="):
                offer = (first.lower(), {})
                offers.append(offer)
                part = rest.strip()
            if part and offer is not None:
                key, equal, value = part.partition("=")
                key = key.strip().lower()
                value = value.strip()
                params = offer[1]
                if not equal or not key or key in params or not value:
                    params[""] = ""
                elif value[0] == '"' and value[-1:] == '"':
                    params[key] = value[1:-1]
                elif '"' not in value:
                    params[key] = value
                else:
                    params[""] = ""
    return offers


def digest_option(params, strict):
    if "" in params or "realm" not in params or not params.get("nonce"):
        return None
    # RFC 7616 defaults to MD5 for legacy challenges. Match uploader
    # interoperability in standard mode and reject MD5 in strict mode.
    alg = params.get("algorithm", "MD5").upper()
    base = alg.removesuffix("-SESS")
    hashes = {"MD5": (1, "md5"), "SHA-256": (2, "sha256"), "SHA-512-256": (3, "sha512_256")}
    if base not in hashes or (strict and base == "MD5"):
        return None
    qop = ""
    if "qop" in params:
        options = {part.strip().lower() for part in params["qop"].split(",")}
        qop = next((supported for supported in ("auth", "auth-int") if supported in options), "")
        if not qop:
            return None
    strength, algorithm = hashes[base]
    return (strength, algorithm, alg, qop, params)


def digest_header(option, credentials, target, cnonce):
    # Digest covers the CONNECT authority and negotiated algorithm. The
    # verifier opens CONNECT before handing the tunnel to curl/libssh.
    _, algorithm, wire_algorithm, qop, params = option

    def hash_bytes(data):
        return hashlib.new(algorithm, data).hexdigest()

    def hash_fields(*parts):
        return hash_bytes(":".join(parts).encode("utf-8"))

    user, password = credentials
    realm, nonce = params["realm"], params["nonce"]
    ha1 = hash_fields(user, realm, password)
    session = wire_algorithm.endswith("-SESS")
    if session:
        ha1 = hash_fields(ha1, nonce, cnonce)
    ha2 = hash_fields("CONNECT", target)
    if qop == "auth-int":
        ha2 = hash_fields("CONNECT", target, hash_bytes(b""))
    response = hash_fields(ha1, nonce, ha2)
    if qop:
        response = hash_fields(ha1, nonce, "00000001", cnonce, qop, ha2)
    fields = {"username": user, "realm": realm, "nonce": nonce, "uri": target, "response": response}
    if "opaque" in params:
        fields["opaque"] = params["opaque"]
    if qop or session:
        fields["cnonce"] = cnonce
    encoded = ['{}="{}"'.format(name, value.replace("\\", "\\\\").replace('"', '\\"'))
               for name, value in fields.items()]
    encoded.append("algorithm=" + wire_algorithm)
    if qop:
        encoded.extend(("qop=" + qop, "nc=00000001"))
    return "Digest " + ", ".join(encoded)


def proxy_auth(headers, credentials, target, strict):
    if not credentials:
        raise VerificationError("proxy requires unavailable credentials")
    offers = auth_offers(headers)
    digest = [params for scheme, params in offers if scheme == "digest"]
    if digest:
        options = [digest_option(params, strict) for params in digest]
        selected = max((item for item in options if item), key=lambda item: item[0], default=None)
        if selected is None:
            raise VerificationError("proxy offered no permitted Digest challenge")
        return clean_setting(digest_header(selected, credentials, target, secrets.token_hex(16)))
    if any(scheme == "basic" and "" not in params for scheme, params in offers) and ":" not in credentials[0]:
        return "Basic " + base64.b64encode(":".join(credentials).encode("utf-8")).decode("ascii")
    raise VerificationError("proxy offered no supported authentication challenge")


def fips_enabled(env):
    if env.get("SFTP_FIPS", "").lower() in ("1", "true", "only", "on"):
        return True
    try:
        return Path("/proc/sys/crypto/fips_enabled").read_text().strip() == "1"
    except OSError:
        return False


def proxy_tls_context(bundle):
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    try:
        if bundle is None:
            context.load_default_certs()
        else:
            context.load_verify_locations(cafile=bundle)
    except (OSError, ValueError):
        raise VerificationError("configured proxy CA is unavailable or invalid") from None
    return context


def open_proxy_tunnel(proxy, target, trust, strict):
    authorization = None
    for _ in range(2):
        tunnel = socket.create_connection((proxy.host, proxy.port), timeout=15)
        try:
            if proxy.scheme == "https":
                tunnel = trust.wrap_socket(tunnel, server_hostname=proxy.host)
            fields = ["CONNECT {} HTTP/1.1".format(target), "Host: " + target]
            if authorization:
                fields.append("Proxy-Authorization: " + authorization)
            tunnel.sendall(("\r\n".join(fields) + "\r\n\r\n").encode("utf-8"))
            # Avoid reading ahead into the SSH banner sent after CONNECT.
            with tunnel.makefile("rb", buffering=0) as response:
                status = re.fullmatch(rb"HTTP/1\.[01] ([1-5][0-9]{2})(?: [^\r\n]*)?\r\n", response.readline(4096))
                if status is None:
                    raise VerificationError("invalid proxy CONNECT response")
                headers = http.client.parse_headers(response)
            code = int(status[1])
            if code == 200:
                return tunnel
        except ssl.SSLCertVerificationError:
            tunnel.close()
            raise VerificationError("HTTPS proxy trust verification failed") from None
        except http.client.HTTPException:
            tunnel.close()
            raise VerificationError("invalid proxy CONNECT headers") from None
        except (OSError, VerificationError):
            tunnel.close()
            raise
        tunnel.close()
        if code != 407 or authorization:
            raise VerificationError("proxy CONNECT failed (HTTP status {})".format(code))
        authorization = proxy_auth(headers.get_all("Proxy-Authenticate", []), proxy.credentials, target, strict)
    raise VerificationError("proxy CONNECT failed")


@contextmanager
def local_tunnel(tunnel):
    # UBI curl's libssh backend cannot carry SSH over an HTTPS proxy
    # socket. Relay the already verified tunnel to curl on private loopback.
    stop = threading.Event()
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
        listener.bind(("127.0.0.1", 0))
        listener.listen(1)
        listener.settimeout(0.25)
        port = listener.getsockname()[1]

        def relay():
            try:
                while not stop.is_set():
                    try:
                        client, _ = listener.accept()
                    except socket.timeout:
                        continue
                    break
                else:
                    return
                with client:
                    client.settimeout(5)
                    peers = {client: tunnel, tunnel: client}
                    while not stop.is_set():
                        ready, _, _ = select.select(peers, [], [], 0.25)
                        if isinstance(tunnel, ssl.SSLSocket) and tunnel.pending() and tunnel not in ready:
                            ready.append(tunnel)
                        for source in ready:
                            data = source.recv(65536)
                            if not data:
                                return
                            peers[source].sendall(data)
            except OSError:
                return

        worker = threading.Thread(target=relay, daemon=True)
        worker.start()
        try:
            yield port
        finally:
            stop.set()
            worker.join(timeout=1)


def curl_config(options):
    # Keep the password and proxy authorization out of the process arguments.
    for name, value in options:
        safe = clean_setting(str(value)).replace("\\", "\\\\").replace('"', '\\"')
        yield '{} = "{}"\n'.format(name, safe)


def download(env, directory, max_bytes):
    host, port = host_port(env["SFTP_HOST"], 22)
    target = authority(host, port)
    remote = clean_setting(env["SFTP_REMOTE_PATH"])
    if any(part in ("", ".", "..", "~") for part in remote.split("/")):
        raise VerificationError("remote path must identify one relative file")
    if not env["SFTP_USERNAME"] or not env["SFTP_PASSWORD"] or ":" in env["SFTP_USERNAME"]:
        raise VerificationError("invalid SFTP credentials")
    proxy = proxy_from_env(host, port, env)
    bundle = env.get("SFTP_PROXY_CA")
    trust = proxy_tls_context(bundle) if bundle is not None or proxy and proxy.scheme == "https" else None
    credential = env["SFTP_USERNAME"] + ":" + env["SFTP_PASSWORD"]
    result = directory / "archive.tar.gz"
    options = [
        ("user", credential),
        ("output", result),
        ("max-filesize", max_bytes),
        ("proxy", ""),
        ("noproxy", "*"),
    ]

    def fetch(address):
        url = ("url", "sftp://" + address + "/~/" + quote(remote, safe="/"))
        transfer = subprocess.run(
            ["curl", "--disable", "--config", "-", "--silent", "--globoff", "--path-as-is",
             "--proto", "=sftp", "--insecure", "--connect-timeout", "15", "--max-time", "120"],
            input="".join(curl_config([url, *options])), text=True, stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL, check=False, timeout=125,
            env={"PATH": os.defpath, "LANG": "C"},
        )
        if transfer.returncode:
            raise VerificationError("SFTP download failed (curl status {})".format(transfer.returncode))

    # The fixture host key is ephemeral. HTTPS proxy trust is checked
    # separately, before curl connects to the SSH endpoint.
    if proxy:
        with open_proxy_tunnel(proxy, target, trust, fips_enabled(env)) as tunnel, local_tunnel(tunnel) as port:
            fetch(authority("127.0.0.1", port))
    else:
        fetch(target)
    return result


def logical_member(name):
    return name[2:] if name.startswith("./") else name


def expected_from_env(env):
    member = logical_member(clean_setting(env["SFTP_EXPECTED_MEMBER"]))
    if any(part in ("", ".", "..") for part in member.split("/")):
        raise VerificationError("expected path must identify one archive member")
    content = env["SFTP_EXPECTED_CONTENT"].encode("utf-8")
    sha = env.get("SFTP_EXPECTED_SHA256", "").lower()
    if sha and not re.fullmatch(r"[0-9a-f]{64}", sha):
        raise VerificationError("invalid expected archive digest")
    size = int(env.get("SFTP_EXPECTED_SIZE", "0"))
    maximum = int(env.get("SFTP_MAX_BYTES", str(1024**3)))
    if not 0 <= size <= maximum or maximum == 0:
        raise VerificationError("invalid archive size limits")
    return ExpectedArchive(member, content, sha, size, maximum)


def verify_archive(filename, expected):
    size = filename.stat().st_size
    if not 0 < size <= expected.max_bytes or (expected.size and size != expected.size):
        raise VerificationError("archive size check failed")
    for command in (
        ["gzip", "--test", "--", filename],
        ["tar", "--list", "--gzip", "--warning=alone-zero-block", "--file", filename],
    ):
        result = subprocess.run(command, timeout=120, stdout=subprocess.DEVNULL,
                                stderr=subprocess.PIPE, check=False, env={"PATH": os.defpath, "LANG": "C"})
        if result.returncode or result.stderr:
            raise VerificationError("archive integrity check failed")
    with filename.open("rb") as stream:
        digest = hashlib.sha256()
        for chunk in iter(lambda: stream.read(262144), b""):
            digest.update(chunk)
        sha = digest.hexdigest()
    if expected.sha256 and not hmac.compare_digest(expected.sha256, sha):
        raise VerificationError("archive digest check failed")

    matches = 0
    with gzip.open(filename, "rb") as binary, tarfile.open(fileobj=binary, mode="r:") as archive:
        for entry in archive:
            if logical_member(entry.name) != expected.member:
                continue
            matches += 1
            if matches != 1 or not entry.isreg() or entry.size != len(expected.content):
                raise VerificationError("expected archive member metadata differs")
            with archive.extractfile(entry) as data:
                if not hmac.compare_digest(data.read(len(expected.content) + 1), expected.content):
                    raise VerificationError("expected archive member contents differ")
        # GNU tar 1.34 accepts a stream cut off at a member boundary. Verify
        # both end blocks at the first header after the last member.
        binary.seek(archive.offset)
        if binary.read(1024) != bytes(1024):
            raise VerificationError("archive integrity check failed")
        for chunk in iter(lambda: binary.read(262144), b""):
            if any(chunk):
                raise VerificationError("archive integrity check failed")
    if matches != 1:
        raise VerificationError("expected archive member is missing")
    return {"bytes": size, "sha256": sha, "member": expected.member}


def main():
    try:
        expected = expected_from_env(os.environ)
        with tempfile.TemporaryDirectory(prefix="sftp-verify-") as directory:
            filename = download(os.environ, Path(directory), expected.max_bytes)
            try:
                result = verify_archive(filename, expected)
            except VerificationError as error:
                print("archive verification failed: {}".format(error), file=sys.stderr)
                return 1
            except (EOFError, tarfile.TarError):
                print("archive verification failed: archive parsing failed", file=sys.stderr)
                return 1
            print(json.dumps(result, ensure_ascii=True))
    except VerificationError as error:
        print("SFTP verification failed: {}".format(error), file=sys.stderr)
        return 1
    except (OSError, ValueError, KeyError, subprocess.SubprocessError):
        print("SFTP verification failed: invalid inputs or unavailable verifier tooling", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
