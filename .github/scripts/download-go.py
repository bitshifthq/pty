"""Download the exact Go archive selected by the quality job."""

import hashlib
import json
import sys
import urllib.request

version, target_os, arch, destination = sys.argv[1:]
with urllib.request.urlopen("https://go.dev/dl/?mode=json&include=all", timeout=60) as index:
    releases = json.load(index)

for release in releases:
    if release["version"] == f"go{version}":
        for archive in release["files"]:
            if (archive["kind"], archive["os"], archive["arch"]) == ("archive", target_os, arch):
                filename = archive["filename"]
                with urllib.request.urlopen(f"https://go.dev/dl/{filename}", timeout=120) as source:
                    data = source.read()
                if hashlib.sha256(data).hexdigest() != archive["sha256"]:
                    sys.exit(f"SHA-256 mismatch for {filename}")
                with open(destination, "wb") as output:
                    output.write(data)
                print(f"Verified {filename}")
                sys.exit(0)

sys.exit(f"No published Go {version} archive for {target_os}/{arch}")
