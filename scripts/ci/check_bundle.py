"""Validate Docker save output without extracting archive contents to disk."""
import argparse
import hashlib
import json
from pathlib import PurePosixPath
import re
import tarfile


USERS = {"tg-bot": "10001:10001", "voice-agent": "10001:10001", "asterisk": "10002:10002"}


def require(condition, reason):
    if not condition:
        raise ValueError(reason)


def validate(filename, revision, local=False):
    require(re.fullmatch(r"[a-f0-9]{40}", revision), "expected a full source SHA")
    tag = ("local-" if local else "") + revision
    expected = {f"concierge/{name}:{tag}": uid for name, uid in USERS.items()}
    with tarfile.open(filename, "r:gz") as archive:
        files = set()
        for item in archive:
            require(not item.name.startswith("/") and ".." not in PurePosixPath(item.name).parts,
                    "invalid archive path")
            if item.isdir():
                continue
            require(item.isfile() and item.name not in files, "unexpected link or duplicate")
            files.add(item.name)
            if item.name.startswith("blobs/sha256/"):
                with archive.extractfile(item) as data:
                    digest = hashlib.file_digest(data, "sha256").hexdigest()
                require(digest == item.name.split("/")[-1], "invalid image blob checksum")

        def read_json(path):
            require(path in files and archive.getmember(path).size <= 4 * 1024 * 1024, "missing or oversized metadata")
            with archive.extractfile(path) as data:
                return json.load(data)

        entries = read_json("manifest.json")
        require(len(entries) == len(expected), "expected exactly three images")
        seen = set()
        for entry in entries:
            tags = entry["RepoTags"]
            require(len(tags) == 1, "unexpected alias")
            name = tags[0].removeprefix("docker.io/")
            require(name in expected and name not in seen, "wrong or repeated tag")
            seen.add(name)
            image = read_json(entry["Config"])
            conf = image["config"]
            require(image["os"] == "linux" and image["architecture"] == "amd64", "wrong platform")
            require(conf["User"] == expected[name], "unexpected runtime user")
            require(conf["Labels"]["org.opencontainers.image.revision"] == revision, "revision mismatch")
            require(all(v.partition("=")[0] in {"PATH", "TZ"} for v in conf.get("Env", [])),
                    "unexpected runtime environment")
            require(entry["Layers"] and all(layer in files for layer in entry["Layers"]), "missing layers")
        if "index.json" in files:
            manifests = read_json("index.json")["manifests"]
            require(len(manifests) == len(expected), "unexpected OCI manifest count")
            for manifest in manifests:
                name = manifest.get("annotations", {}).get("io.containerd.image.name")
                if name:
                    require(name.removeprefix("docker.io/") in expected, "unexpected containerd image name")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive")
    parser.add_argument("revision")
    parser.add_argument("--local", action="store_true", help="expect local- prefixed development tags")
    args = parser.parse_args()
    validate(args.archive, args.revision, args.local)
    print("Verified three linux/amd64 images for", args.revision)
