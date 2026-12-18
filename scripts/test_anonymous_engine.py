"""Exercise the full anonymous pull using only an in-memory registry."""
import hashlib
import io
import json
from pathlib import Path
import sys
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import anonymous_engine as engine
import engine_source_release as public


class AnonymousPull(unittest.TestCase):
    def setUp(self):
        self.graph()
        self.requests = []
        self.opener = patch.object(engine, "build_opener", return_value=self)
        self.factory = self.opener.start()
        self.addCleanup(self.opener.stop)

    def graph(self, *, arch="arm64", config_arch="arm64", size_error=0, single=False):
        self.objects = {engine.TOKEN: b'{"token":"anonymous"}'}

        def add(kind, media, data):
            raw = data if isinstance(data, bytes) else json.dumps(data).encode()
            digest = "sha256:" + hashlib.sha256(raw).hexdigest()
            self.objects[engine.API + kind + "/" + digest] = raw
            return dict(digest=digest, size=len(raw), mediaType=media)

        manifests = []
        for platform, actual in (("amd64", "amd64"), (arch, config_arch)):
            config = add("blobs", engine.CONFIG, dict(os="linux", architecture=actual))
            layers = [add("blobs", "application/vnd.oci.image.layer.v1.tar+gzip", (platform + str(i)).encode())
                      for i in range(2)]
            layers[-1]["size"] += size_error
            manifest = add("manifests", engine.MANIFEST, dict(schemaVersion=2, mediaType=engine.MANIFEST,
                                                             config=config, layers=layers))
            manifest["platform"] = dict(os="linux", architecture=platform)
            manifests.append(manifest)
        if single:
            manifests.pop()
        index = add("manifests", engine.INDEX, dict(schemaVersion=2, mediaType=engine.INDEX, manifests=manifests))
        self.image = engine.PREFIX + index["digest"]

    def open(self, request, timeout):
        self.assertEqual(request.get_method(), "GET")
        url = request.full_url
        self.requests.append(url)
        auth = request.get_header("Authorization")
        if url == engine.TOKEN:
            self.assertIsNone(auth)
        else:
            self.assertEqual(auth, "Bearer anonymous")
        stream = io.BytesIO(self.objects[url])
        stream.status = 200
        return stream

    def test_every_blob_pulled_on_every_attempt(self):
        for _ in range(2):
            self.requests.clear()
            engine.verify(self.image)
            self.assertCountEqual(self.requests, self.objects.keys())
            self.assertEqual(self.requests[0], engine.TOKEN)
            self.assertEqual(len(self.requests), 10)
            self.assertEqual(self.factory.call_args.args[0].proxies, {})
        self.assertEqual(self.factory.call_count, 2)

    def test_failure_at_every_level_and_full_retry(self):
        for url in list(self.objects):
            with self.subTest(url=url):
                data = self.objects.pop(url)
                with self.assertRaises(KeyError):
                    engine.verify(self.image)
                self.objects[url] = b"!" + data[1:]
                with self.assertRaises(ValueError):
                    engine.verify(self.image)
                self.objects[url] = data
        engine.verify(self.image)

    def test_unauthorized_layer_fails_before_retry(self):
        target = next(url for url, raw in self.objects.items() if raw == b"arm641")
        request = self.open

        def interrupted(req, timeout):
            if req.full_url == target:
                raise PermissionError("anonymous pull denied")
            return request(req, timeout)

        with patch.object(self, "open", side_effect=interrupted):
            with self.assertRaisesRegex(PermissionError, "denied"):
                engine.verify(self.image)
        self.requests.clear()
        engine.verify(self.image)
        self.assertCountEqual(self.requests, self.objects.keys())

    def test_platform_size_and_origin(self):
        for changes in (dict(single=True), dict(arch="amd64"), dict(config_arch="amd64"), dict(size_error=1), dict(size_error=-1)):
            self.graph(**changes)
            with self.assertRaises(ValueError):
                engine.verify(self.image)
        for bad in (self.image.replace("ghcr.io", "example.org"), engine.PREFIX + "latest"):
            with self.assertRaises(ValueError):
                engine.verify(bad)

    def test_redirect_drops_ticket_and_refuses_downgrade(self):
        req = engine.Request(engine.API + "blobs/sha256:example")
        req.add_unredirected_header("Authorization", "Bearer anonymous")
        redirect = engine.BlobRedirect().redirect_request
        cdn = "https://pkg-containers.githubusercontent.com/blob"
        self.assertFalse(redirect(req, None, 307, "", {}, cdn).has_header("Authorization"))
        for url in ("http://pkg-containers.githubusercontent.com/blob", "https://example.org/"):
            with self.assertRaises(ValueError):
                redirect(req, None, 307, "", {}, url)

    def test_batch_check_network_failure_redaction_and_clean_process(self):
        with patch.object(public.subprocess, "run") as run:
            public.check_engine(self.image)
            self.assertEqual(run.call_args.kwargs["env"], {})
            self.assertEqual(run.call_args.args[0][1:4], ["-I", "-S", "-B"])
            self.assertEqual(run.call_args.args[0][-1], self.image)
            self.assertTrue(run.call_args.kwargs["check"])
        original_exit = sys.exit
        with (patch.object(engine, "sys") as runtime, patch.object(Path, "read_bytes") as read,
              patch.dict(engine.os.environ, {}, clear=True)):
            with patch.dict(engine.os.environ, {"DOCKER_CONFIG": "synthetic"}):
                runtime.exit = original_exit
                with self.assertRaises(SystemExit):
                    engine.main([self.image])
                self.factory.assert_not_called()
            runtime.exit = original_exit
            good = json.dumps({"engine_image": self.image}).encode()
            read.side_effect = [good, b'{"engine_image":"other"}']
            with self.assertRaisesRegex(SystemExit, "Anonymous engine download failed"):
                engine.main([self.image, "--batch"])
            self.factory.assert_not_called()
            read.side_effect = [good, good]
            self.factory.side_effect = TimeoutError("private-query")
            with self.assertRaisesRegex(SystemExit, "Check GHCR") as failure:
                engine.main([self.image, "--batch"])
            self.assertNotIn("private-query", str(failure.exception))
            self.factory.assert_called_once()


if __name__ == "__main__":
    unittest.main()
