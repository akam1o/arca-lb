# Copyright 2025 ArcaLB Authors
# SPDX-License-Identifier: Apache-2.0

"""Unit tests for the direct Controller REST client and driver mode."""

import io
import json
import threading
import unittest
import urllib.error
from unittest import mock

from kubernetes import client as k8s_client
from oslo_config import cfg

from octavia_arca_driver import constants
from octavia_arca_driver.controller_client import (
    ControllerVirtualIPClient,
    ControllerVirtualIPStatusWatcher,
)
from octavia_arca_driver.driver import ArcaLBDriver


class FakeResponse:
    def __init__(self, payload, status=200):
        self._payload = payload
        self.status = status

    def read(self):
        if self._payload is None:
            return b""
        return json.dumps(self._payload).encode("utf-8")

    def __enter__(self):
        return self

    def __exit__(self, *_args):
        return False


class FakeOpener:
    def __init__(self, responses=None):
        self.responses = list(responses or [])
        self.requests = []

    def open(self, request, timeout=None):
        self.requests.append({
            "method": request.get_method(),
            "url": request.full_url,
            "headers": dict(request.header_items()),
            "body": json.loads(request.data.decode("utf-8"))
            if request.data else None,
            "timeout": timeout,
        })
        response = self.responses.pop(0) if self.responses else FakeResponse({})
        if isinstance(response, Exception):
            raise response
        return response


def make_http_error(status, message):
    body = io.BytesIO(json.dumps({"error": message}).encode("utf-8"))
    return urllib.error.HTTPError(
        "https://controller.test/api/v1/vips",
        status,
        message,
        {},
        body,
    )


def make_client(opener, namespace="default"):
    with mock.patch(
        "octavia_arca_driver.controller_client.ssl.create_default_context"
    ) as context_cls, mock.patch(
        "octavia_arca_driver.controller_client.urllib.request.build_opener",
        return_value=opener,
    ):
        context_cls.return_value = mock.MagicMock()
        client = ControllerVirtualIPClient(
            "https://controller.test:9444/",
            "/etc/arca-lb/controller-ca.crt",
            "/etc/arca-lb/client.crt",
            "/etc/arca-lb/client.key",
            namespace=namespace,
            timeout=3,
        )
    return client, context_cls


class TestControllerVirtualIPClient(unittest.TestCase):
    def test_init_requires_endpoint_and_mtls_files(self):
        with self.assertRaises(ValueError):
            ControllerVirtualIPClient("", "ca", "cert", "key")
        with self.assertRaises(ValueError):
            ControllerVirtualIPClient("https://controller", "", "cert", "key")

    def test_init_configures_mtls(self):
        opener = FakeOpener()
        client, context_cls = make_client(opener)
        context_cls.assert_called_once_with(
            cafile="/etc/arca-lb/controller-ca.crt"
        )
        context_cls.return_value.load_cert_chain.assert_called_once_with(
            certfile="/etc/arca-lb/client.crt",
            keyfile="/etc/arca-lb/client.key",
        )
        self.assertEqual(client.namespace, "default")

    def test_create_virtualip_posts_with_annotations_and_idempotency_key(self):
        created = {
            "metadata": {"name": "vip-1", "namespace": "default"},
            "spec": {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
        }
        opener = FakeOpener([FakeResponse(created, status=201)])
        client, _ = make_client(opener)
        annotations = {
            constants.ANNOTATION_LB_ID: "lb-1111",
            constants.ANNOTATION_LISTENER_ID: "listener-1111",
        }
        spec = {"address": "203.0.113.10", "port": 80, "protocol": "TCP"}

        result = client.create_virtualip(
            "vip-1", spec, annotations=annotations
        )

        self.assertEqual(result, created)
        request = opener.requests[0]
        self.assertEqual(request["method"], "POST")
        self.assertEqual(
            request["url"], "https://controller.test:9444/api/v1/vips"
        )
        self.assertEqual(request["timeout"], 3)
        self.assertEqual(request["body"]["metadata"]["name"], "vip-1")
        self.assertEqual(request["body"]["metadata"]["namespace"], "default")
        self.assertEqual(
            request["body"]["metadata"]["annotations"], annotations
        )
        self.assertEqual(request["body"]["spec"], spec)
        key = request["headers"]["Idempotency-key"]
        self.assertTrue(key.startswith("octavia-create-vip-1-"))

    def test_create_retry_uses_same_idempotency_key(self):
        opener = FakeOpener([FakeResponse({}), FakeResponse({})])
        client, _ = make_client(opener)
        spec = {"address": "203.0.113.10", "port": 80, "protocol": "TCP"}
        client.create_virtualip("vip-1", spec, annotations={"a": "b"})
        client.create_virtualip("vip-1", spec, annotations={"a": "b"})
        self.assertEqual(
            opener.requests[0]["headers"]["Idempotency-key"],
            opener.requests[1]["headers"]["Idempotency-key"],
        )

    def test_update_virtualip_puts_resource_version_and_annotations(self):
        updated = {"metadata": {"resourceVersion": "42"}}
        opener = FakeOpener([FakeResponse(updated)])
        client, _ = make_client(opener, namespace="arca lb")
        spec = {"address": "203.0.113.10", "port": 80, "protocol": "TCP"}
        annotations = {constants.ANNOTATION_POOL_ID: "pool-1"}

        result = client.update_virtualip(
            "vip/1",
            spec,
            annotations=annotations,
            resource_version="41",
        )

        self.assertEqual(result, updated)
        request = opener.requests[0]
        self.assertEqual(request["method"], "PUT")
        self.assertIn("/api/v1/vips/arca%20lb/vip%2F1", request["url"])
        self.assertEqual(
            request["body"]["metadata"]["resourceVersion"], "41"
        )
        self.assertEqual(
            request["body"]["metadata"]["annotations"], annotations
        )
        self.assertEqual(request["body"]["spec"], spec)

    def test_delete_and_get_treat_missing_virtualip_as_idempotent(self):
        opener = FakeOpener([
            make_http_error(404, "not found"),
            make_http_error(404, "not found"),
        ])
        client, _ = make_client(opener)

        client.delete_virtualip("missing")
        self.assertIsNone(client.get_virtualip("missing"))
        self.assertEqual(opener.requests[0]["method"], "DELETE")
        self.assertEqual(opener.requests[1]["method"], "GET")

    def test_request_errors_are_raised_as_api_exceptions(self):
        opener = FakeOpener([make_http_error(403, "owned by another")])
        client, _ = make_client(opener)
        with self.assertRaises(k8s_client.exceptions.ApiException) as ctx:
            client.get_virtualip("vip-1")
        self.assertEqual(ctx.exception.status, 403)
        self.assertIn("owned by another", ctx.exception.reason)

    def test_find_helpers_filter_annotations(self):
        lb_vip = {
            "metadata": {
                "name": "vip-1",
                "annotations": {
                    constants.ANNOTATION_LB_ID: "lb-1",
                    constants.ANNOTATION_LISTENER_ID: "listener-1",
                    constants.ANNOTATION_POOL_ID: "pool-1",
                },
            },
        }
        other = {"metadata": {"name": "vip-2", "annotations": {}}}
        opener = FakeOpener([
            FakeResponse({"items": [lb_vip, other]})
            for _ in range(4)
        ])
        client, _ = make_client(opener)
        self.assertEqual(client.find_by_loadbalancer("lb-1"), [lb_vip])
        self.assertEqual(client.find_by_listener("listener-1"), lb_vip)
        self.assertEqual(client.find_by_pool("pool-1"), lb_vip)
        self.assertIsNone(client.find_by_listener("listener-missing"))

    def test_resource_name_matches_kubernetes_client(self):
        client, _ = make_client(FakeOpener())
        from octavia_arca_driver.k8s_client import VirtualIPClient

        k8s_client_instance = VirtualIPClient.__new__(VirtualIPClient)
        self.assertEqual(
            client._resource_name("lb-1", "listener-1"),
            k8s_client_instance._resource_name("lb-1", "listener-1"),
        )


class TestControllerVirtualIPStatusWatcher(unittest.TestCase):
    def test_poll_loop_syncs_items_and_tracks_callback_failures(self):
        item = {
            "metadata": {
                "name": "vip-1",
                "annotations": {constants.ANNOTATION_LB_ID: "lb-1"},
            },
        }
        client = mock.MagicMock()
        client.list_virtualips.return_value = {"items": [item]}
        with mock.patch(
            "octavia_arca_driver.controller_client."
            "ControllerVirtualIPClient",
            return_value=client,
        ):
            watcher = ControllerVirtualIPStatusWatcher(
                "https://controller.test:9444",
                "ca",
                "cert",
                "key",
                sync_interval=1,
            )
        watcher._callback_retry_delays = []
        seen = []
        done = threading.Event()
        attempts = {"count": 0}

        def callback(event_type, obj):
            attempts["count"] += 1
            if attempts["count"] == 1:
                raise RuntimeError("transient")
            seen.append((event_type, obj))
            done.set()

        watcher.start(callback)
        self.assertTrue(done.wait(timeout=2))
        watcher.stop()

        self.assertEqual(seen, [("SYNC", item)])
        self.assertEqual(watcher.callback_failures_total, 1)
        self.assertEqual(watcher.callback_failure_streak, 0)
        self.assertFalse(watcher.health()["running"])


class TestDriverControllerMode(unittest.TestCase):
    @mock.patch("octavia_arca_driver.driver.driver_lib.DriverLibrary")
    @mock.patch(
        "octavia_arca_driver.driver.ControllerVirtualIPStatusWatcher"
    )
    @mock.patch("octavia_arca_driver.driver.ControllerVirtualIPClient")
    def test_controller_mode_constructs_rest_clients(
        self, client_cls, watcher_cls, driver_lib_cls
    ):
        conf = cfg.ConfigOpts()
        constants.register_opts(conf)
        conf.set_override(
            "connection_mode", "controller", group="driver_arca"
        )
        conf.set_override(
            "controller_endpoint",
            "https://controller.test:9444",
            group="driver_arca",
        )
        conf.set_override(
            "controller_ca_file", "/ca.crt", group="driver_arca"
        )
        conf.set_override(
            "controller_cert_file", "/client.crt", group="driver_arca"
        )
        conf.set_override(
            "controller_key_file", "/client.key", group="driver_arca"
        )
        conf.set_override(
            "controller_timeout", 5.0, group="driver_arca"
        )
        conf.set_override(
            "status_sync_interval", 10, group="driver_arca"
        )
        driver_lib_cls.return_value = mock.MagicMock()
        with mock.patch("octavia_arca_driver.driver.CONF", conf):
            driver = ArcaLBDriver()
        self.assertIs(driver._k8s, client_cls.return_value)
        self.assertIs(driver._status_watcher, watcher_cls.return_value)
        client_cls.assert_called_once_with(
            endpoint="https://controller.test:9444",
            ca_file="/ca.crt",
            cert_file="/client.crt",
            key_file="/client.key",
            namespace="arca-lb-system",
            timeout=5.0,
        )
        watcher_cls.return_value.start.assert_called_once_with(
            driver._on_virtualip_status_change
        )

    @mock.patch("octavia_arca_driver.driver.driver_lib.DriverLibrary")
    def test_controller_mode_requires_mtls_files(self, driver_lib_cls):
        conf = cfg.ConfigOpts()
        constants.register_opts(conf)
        conf.set_override(
            "connection_mode", "controller", group="driver_arca"
        )
        conf.set_override(
            "controller_endpoint",
            "https://controller.test:9444",
            group="driver_arca",
        )
        driver_lib_cls.return_value = mock.MagicMock()
        with mock.patch("octavia_arca_driver.driver.CONF", conf), \
                self.assertRaises(ValueError):
            ArcaLBDriver()


if __name__ == "__main__":
    unittest.main()
