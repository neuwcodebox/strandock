"""Publish version-pinned, HTTPS-distributed bootstraps for a signed release."""
import argparse
import base64
import hashlib
import json
import re
from pathlib import Path

ARTIFACTS = {
    "LINUX_AMD64_SHA256": "strandock-linux-amd64",
    "LINUX_ARM64_SHA256": "strandock-linux-arm64",
    "WINDOWS_AMD64_SHA256": "strandock-windows-amd64.exe",
}


def render(directory: Path, version: str, public_key: str) -> None:
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", version):
        raise ValueError("A stable vMAJOR.MINOR.PATCH release tag is required")
    if len(base64.b64decode(public_key, validate=True)) != 32:
        raise ValueError("Invalid release public key")
    manifest = json.loads((directory / "manifest.json").read_text(encoding="utf-8"))
    if not isinstance(manifest, list) or len(manifest) != len(ARTIFACTS):
        raise ValueError("Expected exactly one manifest per supported artifact")
    fields = {"RELEASE_VERSION": version, "RELEASE_PUBLIC_KEY": public_key}
    for field, name in ARTIFACTS.items():
        with (directory / name).open("rb") as artifact:
            digest = hashlib.file_digest(artifact, "sha256").hexdigest()
        matching = [m for m in manifest if m.get("url") == "/v1/releases/" + name]
        if (
            len(matching) != 1
            or matching[0].get("version") != version
            or matching[0].get("sha256") != digest
            or not matching[0].get("signature")
        ):
            raise ValueError(f"Manifest does not match {name}")
        fields[field] = digest
    for name in ("install.sh", "install.ps1"):
        template = Path(__file__).with_name(name).read_text(encoding="utf-8")
        for field, value in fields.items():
            template = template.replace(f"@{field}@", value)
        if re.search(r"@[A-Z0-9_]+@", template):
            raise ValueError(f"Unresolved bootstrap placeholder in {name}")
        (directory / name).write_text(template, encoding="utf-8", newline="\n")
    (directory / "release-public-key.txt").write_text(public_key + "\n", encoding="utf-8")
    root = Path(__file__).resolve().parent.parent
    compose = (root / "compose.yaml").read_text(encoding="utf-8")
    (directory / "compose.yaml").write_text(compose, encoding="utf-8", newline="\n")
    config = (root / ".env.example").read_text(encoding="utf-8")
    config = config.replace("STRANDOCK_VERSION=latest", f"STRANDOCK_VERSION={version}", 1)
    (directory / "strandock.env.example").write_text(config, encoding="utf-8", newline="\n")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", type=Path, required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--public-key", required=True)
    args = parser.parse_args()
    render(args.directory, args.version, args.public_key)
