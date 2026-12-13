import io
import json
import tarfile
import tempfile
import unittest

from check_bundle import USERS, validate


class BundleTest(unittest.TestCase):
    def write(self, name, mutate):
        revision = "a" * 40
        manifest = []
        with tarfile.open(name, "w:gz") as archive:
            def add(path, data):
                info = tarfile.TarInfo(path)
                payload = json.dumps(data).encode()
                info.size = len(payload)
                archive.addfile(info, io.BytesIO(payload))

            for service, user in USERS.items():
                entry = {"Config": service + ".json", "RepoTags": [f"concierge/{service}:{revision}"],
                         "Layers": ["test-layer"]}
                image = {"os": "linux", "architecture": "amd64",
                         "config": {"User": user, "Labels": {"org.opencontainers.image.revision": revision}}}
                mutate(entry, image)
                manifest.append(entry)
                add(entry["Config"], image)
            add("test-layer", [])
            add("manifest.json", manifest)
        validate(name, revision)

    def test_valid(self):
        with tempfile.TemporaryDirectory() as work:
            self.write(work + "/images.tar.gz", lambda e, i: None)

    def test_reject(self):
        for change in (
            lambda e, i: e.update(RepoTags=["concierge/tg-bot:latest"]),
            lambda e, i: i.update(architecture="arm64"),
            lambda e, i: i["config"].update(User="0"),
            lambda e, i: i["config"].update(Env=["API_KEY=fake"]),
            lambda e, i: i["config"]["Labels"].update({"org.opencontainers.image.revision": "b" * 40}),
            lambda e, i: e.update(Layers=["missing"]),
        ):
            with self.subTest(change=change), tempfile.TemporaryDirectory() as work:
                with self.assertRaises(ValueError):
                    self.write(work + "/images.tar.gz", change)
