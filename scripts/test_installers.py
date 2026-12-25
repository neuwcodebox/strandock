"""Exercise the released installer's public behavior without network or an account."""
import base64
import hashlib
import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

from render_installers import ARTIFACTS, render

VERSION = "v1.2.3"
KEY = base64.b64encode(bytes(range(32))).decode()
LINUX_PAYLOAD = b'#!/bin/sh\nprintf "%s\\n" "$@" >> "$STRANDOCK_TEST_LOG"\n'


class InstallerTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.release = self.root / "release"
        self.release.mkdir()

    def tearDown(self):
        self.temp.cleanup()

    def prepare(self, windows_payload=b"native Windows fixture"):
        manifest = []
        for name in ARTIFACTS.values():
            artifact = self.release / name
            data = windows_payload if name.endswith(".exe") else LINUX_PAYLOAD
            artifact.write_bytes(data)
            manifest.append({"url": "/v1/releases/" + name, "version": VERSION, "sha256": hashlib.sha256(data).hexdigest(), "signature": "fixture"})
        (self.release / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
        render(self.release, VERSION, KEY)

    def assert_registration(self, log):
        calls = log.read_text().splitlines()
        self.assertEqual(calls[:2], ["worker", "register"])
        self.assertEqual(calls[-2:], ["worker", "doctor"])
        args = iter(calls[2:-2])
        values = {}
        for flag in args:
            values[flag] = True if flag == "--service" else next(args)
        self.assertEqual(values, {
            "--service": True,
            "--release-key": KEY,
            "--server": "https://server.example",
            "--name": "Test PC",
            "--description": "Fixture",
        })

    def test_release_installer_assets(self):
        self.prepare()
        for name in ("install.sh", "install.ps1"):
            script = (self.release / name).read_text(encoding="utf-8")
            self.assertIn(VERSION, script)
            self.assertIn(KEY, script)
            self.assertNotIn("@RELEASE_", script)
            self.assertNotIn("_SHA256@", script)
        self.assertIn("ghcr.io/neuwcodebox/strandock:", (self.release / "compose.yaml").read_text())
        self.assertIn("STRANDOCK_VERSION=" + VERSION, (self.release / "strandock.env.example").read_text())
        (self.release / "strandock-linux-amd64").write_bytes(b"corrupted")
        with self.assertRaisesRegex(ValueError, "Manifest does not match"):
            render(self.release, VERSION, KEY)

    @unittest.skipUnless(os.name == "posix" and shutil.which("sha256sum"), "Linux bootstrap test")
    def test_linux_install_and_checksum_failure(self):
        self.prepare()
        mock = self.root / "commands"
        mock.mkdir()
        curl = mock / "curl"
        curl.write_text('''#!/bin/sh
set -eu
while [ "$#" -gt 0 ]; do
 case "$1" in -o) shift; cp "$STRANDOCK_TEST_DOWNLOAD" "$1" ;; esac
 shift
done
''')
        curl.chmod(0o755)
        uname = mock / "uname"
        uname.write_text('#!/bin/sh\ncase "$1" in -s) echo Linux;; -m) echo x86_64;; esac\n')
        uname.chmod(0o755)
        log = self.root / "calls"
        env = dict(os.environ, HOME=str(self.root / "home"), PATH=str(mock) + os.pathsep + os.environ["PATH"], STRANDOCK_TEST_LOG=str(log), STRANDOCK_TEST_DOWNLOAD=str(self.release / "strandock-linux-amd64"))
        args = ["sh", str(self.release / "install.sh"), "--server", "https://server.example", "--name", "Test PC", "--description", "Fixture"]
        self.assertEqual(subprocess.run(args, env=env, capture_output=True).returncode, 0)
        dest = Path(env["HOME"]) / ".local/bin/strandock"
        self.assertEqual(dest.read_bytes(), LINUX_PAYLOAD)
        self.assert_registration(log)
        old = log.read_bytes()
        self.assertNotEqual(subprocess.run(args, env=env, capture_output=True).returncode, 0)
        self.assertEqual(log.read_bytes(), old)
        dest.unlink()
        (self.release / "strandock-linux-amd64").write_bytes(b"corrupt")
        self.assertNotEqual(subprocess.run(args, env=env, capture_output=True).returncode, 0)
        self.assertFalse(dest.exists())
        self.assertEqual(log.read_bytes(), old)

    @unittest.skipUnless(os.name == "nt", "Windows bootstrap test")
    def test_windows_native_architecture_detection(self):
        self.prepare()
        wrapper = self.root / "architecture.ps1"
        wrapper.write_text('''$ErrorActionPreference = 'Stop'
$env:PROCESSOR_ARCHITECTURE = $env:STRANDOCK_TEST_PROCESS_ARCH
$env:PROCESSOR_ARCHITEW6432 = $env:STRANDOCK_TEST_NATIVE_ARCH
function Invoke-WebRequest { throw 'STRANDOCK_TEST_DOWNLOAD_REACHED' }
& ([scriptblock]::Create((Get-Content -LiteralPath $env:STRANDOCK_TEST_INSTALLER -Raw -Encoding UTF8)))
''', encoding="utf-8")
        shells = [shell for shell in ("pwsh", "powershell") if shutil.which(shell)]
        self.assertTrue(shells, "Windows PowerShell must be available")
        for shell in shells:
            for process_arch, native_arch, supported in (
                ("AMD64", "", True),
                ("x86", "AMD64", True),
                ("AMD64", "ARM64", False),
                ("ARM64", "", False),
                ("x86", "", False),
            ):
                with self.subTest(shell=shell, process_arch=process_arch, native_arch=native_arch):
                    env = dict(os.environ, LOCALAPPDATA=str(self.root / "architecture-home"),
                               STRANDOCK_TEST_PROCESS_ARCH=process_arch,
                               STRANDOCK_TEST_NATIVE_ARCH=native_arch,
                               STRANDOCK_TEST_INSTALLER=str(self.release / "install.ps1"),
                               STRANDOCK_TEST_WRAPPER=str(wrapper))
                    command = "& ([scriptblock]::Create((Get-Content -LiteralPath $env:STRANDOCK_TEST_WRAPPER -Raw -Encoding UTF8)))"
                    result = subprocess.run([shell, "-NoProfile", "-NonInteractive", "-Command", command],
                                            env=env, capture_output=True, timeout=30)
                    output = (result.stdout + result.stderr).decode(errors="replace")
                    self.assertNotEqual(result.returncode, 0)
                    if supported:
                        self.assertIn("STRANDOCK_TEST_DOWNLOAD_REACHED", output)
                    else:
                        self.assertIn("Unsupported platform", output)
                        self.assertNotIn("STRANDOCK_TEST_DOWNLOAD_REACHED", output)

    @unittest.skipUnless(os.name == "nt" and shutil.which("pwsh") and shutil.which("go"), "Windows bootstrap test")
    def test_windows_install_and_checksum_failure(self):
        source = self.root / "fixture.go"
        source.write_text('''package main
import ("os"; "strings")
func main(){f,e:=os.OpenFile(os.Getenv("STRANDOCK_TEST_LOG"),os.O_APPEND|os.O_CREATE|os.O_WRONLY,0600);if e!=nil{os.Exit(1)};defer f.Close();f.WriteString(strings.Join(os.Args[1:],"\\n")+"\\n")}
''')
        fixture = self.root / "fixture.exe"
        subprocess.run(["go", "build", "-o", str(fixture), str(source)], check=True, timeout=120)
        self.prepare(fixture.read_bytes())
        log = self.root / "calls"
        home = self.root / "localappdata"
        home.mkdir()
        wrapper = self.root / "wrapper.ps1"
        wrapper.write_text('''$ErrorActionPreference = 'Stop'
function Invoke-WebRequest { param($Uri,$OutFile,[switch]$UseBasicParsing); Copy-Item -LiteralPath $env:STRANDOCK_TEST_DOWNLOAD -Destination $OutFile }
$oldPath = [Environment]::GetEnvironmentVariable('Path','User')
try { & $env:STRANDOCK_TEST_INSTALLER -Server 'https://server.example' -Name 'Test PC' -Description 'Fixture' }
finally { [Environment]::SetEnvironmentVariable('Path',$oldPath,'User') }
''', encoding="utf-8")
        env = dict(os.environ, LOCALAPPDATA=str(home), STRANDOCK_TEST_LOG=str(log), STRANDOCK_TEST_DOWNLOAD=str(self.release / "strandock-windows-amd64.exe"), STRANDOCK_TEST_INSTALLER=str(self.release / "install.ps1"))
        args = ["pwsh", "-NoProfile", "-NonInteractive", "-File", str(wrapper)]
        result = subprocess.run(args, env=env, capture_output=True, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr.decode(errors="replace"))
        dest = home / "Strandock/strandock.exe"
        self.assertEqual(dest.read_bytes(), fixture.read_bytes())
        self.assert_registration(log)
        old = log.read_bytes()
        self.assertNotEqual(subprocess.run(args, env=env, capture_output=True, timeout=60).returncode, 0)
        self.assertEqual(log.read_bytes(), old)
        dest.unlink()
        (self.release / "strandock-windows-amd64.exe").write_bytes(b"corrupt")
        self.assertNotEqual(subprocess.run(args, env=env, capture_output=True, timeout=60).returncode, 0)
        self.assertFalse(dest.exists())
        self.assertEqual(log.read_bytes(), old)


if __name__ == "__main__":
    unittest.main()
