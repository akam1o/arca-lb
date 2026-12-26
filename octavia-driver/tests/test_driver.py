# Copyright 2025 ArcaLB Authors
# SPDX-License-Identifier: Apache-2.0

"""Unit tests for the ArcaLB Octavia provider driver."""

import json
import unittest
from unittest import mock

from kubernetes import client as k8s_client
from octavia_lib.api.drivers import data_models as octavia_data_models
from octavia_lib.api.drivers import exceptions as driver_exc
from oslo_config import cfg

from octavia_arca_driver import constants
from octavia_arca_driver.driver import ArcaLBDriver
from octavia_arca_driver.k8s_client import VirtualIPClient


class FakeObj:
    """Minimal object with to_dict support for test data."""

    def __init__(self, data):
        self._data = data

    def to_dict(self):
        return self._data


class TestDriverOptions(unittest.TestCase):
    """Test Octavia driver configuration validation."""

    def setUp(self):
        self.conf = cfg.ConfigOpts()
        constants.register_opts(self.conf)

    def test_default_listener_options_accept_crd_values(self):
        self.conf.set_override(
            "default_encap_type", "NAT4", group="driver_arca"
        )
        self.conf.set_override("default_dscp", 63, group="driver_arca")

        self.assertEqual(self.conf.driver_arca.default_encap_type, "NAT4")
        self.assertEqual(self.conf.driver_arca.default_dscp, 63)

    def test_default_encap_type_rejects_invalid_value(self):
        with self.assertRaises(ValueError):
            self.conf.set_override(
                "default_encap_type", "INVALID", group="driver_arca"
            )

    def test_default_dscp_rejects_crd_out_of_range_values(self):
        with self.assertRaises(ValueError):
            self.conf.set_override("default_dscp", 0, group="driver_arca")
        with self.assertRaises(ValueError):
            self.conf.set_override("default_dscp", 64, group="driver_arca")

    def test_default_cluster_ref_option(self):
        self.assertEqual(self.conf.driver_arca.default_cluster_ref, "default")
        self.conf.set_override("default_cluster_ref", "internal", group="driver_arca")
        self.assertEqual(self.conf.driver_arca.default_cluster_ref, "internal")


def _make_vip(name, spec, annotations=None, status=None, generation=1,
              resource_version=None):
    """Build a fake VirtualIP dict as returned by the K8s API."""
    if status is None:
        normalized_status = {}
    else:
        normalized_status = dict(status)
        if "conditions" in normalized_status:
            normalized_status["conditions"] = [
                dict(condition)
                for condition in normalized_status["conditions"]
            ]
        if normalized_status.get("conditions"):
            normalized_status.setdefault("observedGeneration", generation)
            for condition in normalized_status["conditions"]:
                condition.setdefault("observedGeneration", generation)

    vip = {
        "apiVersion": "arca.io/v1alpha1",
        "kind": "VirtualIP",
        "metadata": {
            "name": name,
            "namespace": "arca-lb-system",
            "generation": generation,
            "labels": {
                constants.LABEL_MANAGED_BY: constants.LABEL_MANAGED_BY_VALUE,
            },
            "annotations": annotations or {},
        },
        "spec": spec,
        "status": normalized_status,
    }
    if resource_version is not None:
        vip["metadata"]["resourceVersion"] = resource_version
    return vip


class TestParseExpectedCodes(unittest.TestCase):
    def test_single(self):
        self.assertEqual(ArcaLBDriver._parse_expected_codes("200"), [200])

    def test_multiple(self):
        self.assertEqual(ArcaLBDriver._parse_expected_codes("200,201"), [200, 201])

    def test_range(self):
        self.assertEqual(ArcaLBDriver._parse_expected_codes("200-204"),
                         [200, 201, 202, 203, 204])

    def test_mixed(self):
        self.assertEqual(ArcaLBDriver._parse_expected_codes("200,300-302"),
                         [200, 300, 301, 302])

    def test_empty(self):
        self.assertEqual(ArcaLBDriver._parse_expected_codes(""), [200])

    def test_none(self):
        self.assertEqual(ArcaLBDriver._parse_expected_codes(None), [200])

    def test_invalid_token_raises(self):
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            ArcaLBDriver._parse_expected_codes("200,abc")

    def test_reversed_range_raises(self):
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            ArcaLBDriver._parse_expected_codes("204-200")

    def test_out_of_range_code_raises(self):
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            ArcaLBDriver._parse_expected_codes("99")

    def test_empty_list_token_raises(self):
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            ArcaLBDriver._parse_expected_codes("200,")


class TestBuildHealthCheck(unittest.TestCase):
    """Test the _build_health_check helper."""

    @mock.patch("octavia_arca_driver.driver.CONF")
    @mock.patch("octavia_arca_driver.driver.driver_lib.DriverLibrary")
    @mock.patch("octavia_arca_driver.driver.VirtualIPStatusWatcher")
    @mock.patch("octavia_arca_driver.driver.VirtualIPClient")
    def setUp(self, mock_client_cls, mock_watcher_cls, mock_driver_lib_cls,
              mock_conf):
        mock_conf.driver_arca.kubernetes_config = ""
        mock_conf.driver_arca.namespace = "arca-lb-system"
        mock_conf.driver_arca.default_encap_type = "L3DSR"
        mock_conf.driver_arca.default_dscp = 10
        mock_conf.driver_arca.default_cluster_ref = "default"
        mock_conf.driver_arca.status_sync_interval = 10
        self.mock_driver_lib = mock_driver_lib_cls.return_value
        self.mock_driver_lib.get_pool.return_value = None
        self.mock_driver_lib.get_member.return_value = None
        self.mock_driver_lib.get_healthmonitor.return_value = None
        self.mock_driver_lib.update_loadbalancer_status.return_value = None
        self.driver = ArcaLBDriver()
        self.vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 8080, "protocol": "TCP"},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )

    def test_http_monitor(self):
        hm = {
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "http_method": "GET",
            "url_path": "/healthz",
            "expected_codes": "200",
        }
        hc = self.driver._build_health_check(hm, self.vip)
        self.assertEqual(hc["type"], "http")
        self.assertEqual(hc["intervalSeconds"], 10)
        self.assertEqual(hc["timeoutSeconds"], 5)
        self.assertEqual(hc["riseCount"], 3)
        self.assertEqual(hc["fallCount"], 2)
        self.assertEqual(hc["http"]["port"], 8080)
        self.assertEqual(hc["http"]["path"], "/healthz")
        self.assertEqual(hc["http"]["method"], "GET")
        self.assertEqual(hc["http"]["expectedCodes"], [200])

    def test_http_monitor_uses_member_protocol_port(self):
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 9000,
            }],
        })
        hm = {
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
        }

        hc = self.driver._build_health_check(hm, self.vip)

        self.assertEqual(hc["http"]["port"], 9000)

    def test_http_monitor_prefers_member_monitor_port(self):
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "monitor_port": 9001,
                "protocol_port": 9000,
            }],
        })
        hm = {
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
        }

        hc = self.driver._build_health_check(hm, self.vip)

        self.assertEqual(hc["http"]["port"], 9001)

    def test_http_monitor_rejects_mixed_member_ports(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [
                {"member_id": "member-1111", "protocol_port": 9000},
                {"member_id": "member-2222", "protocol_port": 9001},
            ],
        })
        hm = {
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
        }

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver._build_health_check(hm, self.vip)

    def test_tcp_monitor(self):
        hm = {
            "type": "TCP",
            "delay": 5,
            "timeout": 3,
            "max_retries": 2,
        }
        hc = self.driver._build_health_check(hm, self.vip)
        self.assertEqual(hc["type"], "tcp")
        self.assertIn("tcp", hc)
        self.assertEqual(hc["tcp"]["port"], 8080)

    def test_ping_monitor(self):
        hm = {
            "type": "PING",
            "delay": 5,
            "timeout": 3,
            "max_retries": 3,
        }
        hc = self.driver._build_health_check(hm)
        self.assertEqual(hc["type"], "ping")


class TestDriverLifecycle(unittest.TestCase):
    """Test complete Octavia lifecycle operations."""

    @mock.patch("octavia_arca_driver.driver.CONF")
    @mock.patch("octavia_arca_driver.driver.driver_lib.DriverLibrary")
    @mock.patch("octavia_arca_driver.driver.VirtualIPStatusWatcher")
    @mock.patch("octavia_arca_driver.driver.VirtualIPClient")
    def setUp(self, mock_client_cls, mock_watcher_cls, mock_driver_lib_cls,
              mock_conf):
        mock_conf.driver_arca.kubernetes_config = ""
        mock_conf.driver_arca.namespace = "arca-lb-system"
        mock_conf.driver_arca.default_encap_type = "L3DSR"
        mock_conf.driver_arca.default_dscp = 10
        mock_conf.driver_arca.default_cluster_ref = "default"
        mock_conf.driver_arca.status_sync_interval = 10
        self.mock_k8s = mock_client_cls.return_value
        self.mock_k8s._resource_name.side_effect = (
            lambda lb_id, listener_id: f"octavia-{lb_id[:8]}-{listener_id[:8]}"
        )
        self.mock_driver_lib = mock_driver_lib_cls.return_value
        self.mock_driver_lib.get_pool.return_value = None
        self.mock_driver_lib.get_member.return_value = None
        self.mock_driver_lib.get_healthmonitor.return_value = None
        self.mock_driver_lib.update_loadbalancer_status.return_value = None
        self.driver = ArcaLBDriver()

    def test_loadbalancer_create_reports_active_status(self):
        lb_id = "lb-1111"
        loadbalancer = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "203.0.113.10",
        })

        self.driver.loadbalancer_create(loadbalancer)

        self.mock_driver_lib.update_loadbalancer_status.assert_called_once_with({
            "loadbalancers": [{
                "id": lb_id,
                "provisioning_status": "ACTIVE",
                "operating_status": "OFFLINE",
            }],
            "listeners": [],
            "pools": [],
            "members": [],
            "healthmonitors": [],
            "l7policies": [],
            "l7rules": [],
        })

    def test_loadbalancer_create_propagates_status_update_failure(self):
        lb_id = "lb-1111"
        loadbalancer = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "203.0.113.10",
        })
        exc = driver_exc.UpdateStatusError(
            fault_string="status socket unavailable"
        )
        self.mock_driver_lib.update_loadbalancer_status.side_effect = exc

        with self.assertRaises(driver_exc.UpdateStatusError) as raised:
            self.driver.loadbalancer_create(loadbalancer)

        self.assertIs(raised.exception, exc)

    def test_loadbalancer_create_raises_on_status_update_result(self):
        lb_id = "lb-1111"
        loadbalancer = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "203.0.113.10",
        })
        self.mock_driver_lib.update_loadbalancer_status.return_value = {
            "fault_string": "invalid status"
        }

        with self.assertRaises(driver_exc.UpdateStatusError) as raised:
            self.driver.loadbalancer_create(loadbalancer)

        self.assertIn("invalid status", raised.exception.fault_string)

    def test_loadbalancer_create_rejects_invalid_vip_address(self):
        lb_id = "lb-1111"
        loadbalancer = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "not-an-ip",
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.loadbalancer_create(loadbalancer)

        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()
        self.assertEqual(self.driver._loadbalancer_vip(lb_id), "")

    def test_listener_create_creates_virtualip(self):
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": "bbbbbbbb-1111-2222-3333-444444444444",
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
        })

        self.mock_k8s.find_by_loadbalancer.return_value = []
        self.driver.listener_create(listener)

        self.mock_k8s.create_virtualip.assert_called_once()
        args = self.mock_k8s.create_virtualip.call_args
        name = args[0][0]
        spec = args[0][1]
        self.assertIn("octavia-", name)
        self.assertEqual(spec["address"], "203.0.113.10")
        self.assertEqual(spec["port"], 80)
        self.assertEqual(spec["protocol"], "TCP")
        self.assertEqual(spec["encapType"], "L3DSR")
        self.assertEqual(spec["dscp"], 10)
        self.assertEqual(spec["clusterRef"], "default")

    def test_listener_create_rejects_invalid_vip_address(self):
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": "bbbbbbbb-1111-2222-3333-444444444444",
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "not-an-ip",
            "project_id": "test-project",
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(listener)

        self.mock_k8s.create_virtualip.assert_not_called()

    def test_listener_create_rejects_vip_family_for_encap(self):
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": "bbbbbbbb-1111-2222-3333-444444444444",
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "2001:db8::10",
            "project_id": "test-project",
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(listener)

        self.mock_k8s.create_virtualip.assert_not_called()

    def test_listener_create_rejects_invalid_protocol_port(self):
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": "bbbbbbbb-1111-2222-3333-444444444444",
            "protocol": "TCP",
            "protocol_port": 70000,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(listener)

        self.mock_k8s.create_virtualip.assert_not_called()

    def test_listener_create_annotates_default_pool(self):
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": "bbbbbbbb-1111-2222-3333-444444444444",
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
            "default_pool_id": "pool-1111",
        })

        self.driver.listener_create(listener)

        annotations = self.mock_k8s.create_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            annotations[constants.ANNOTATION_POOL_ID], "pool-1111"
        )

    def test_listener_create_patches_existing_virtualip_on_conflict(self):
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener = FakeObj({
            "listener_id": listener_id,
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
        })
        self.mock_k8s.create_virtualip.side_effect = (
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            )
        )
        self.mock_k8s.get_virtualip.return_value = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            {
                constants.ANNOTATION_LB_ID: lb_id,
                constants.ANNOTATION_LISTENER_ID: listener_id,
            },
        )

        self.driver.listener_create(listener)

        self.mock_k8s.update_virtualip.assert_called_once()
        name, spec = self.mock_k8s.update_virtualip.call_args[0]
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(name, "octavia-bbbbbbbb-aaaaaaaa")
        self.assertEqual(spec["address"], "203.0.113.10")
        self.assertEqual(spec["port"], 80)
        self.assertEqual(annotations[constants.ANNOTATION_LB_ID], lb_id)
        self.assertEqual(
            annotations[constants.ANNOTATION_LISTENER_ID], listener_id
        )

    def test_listener_create_conflict_preserves_existing_pool_state(self):
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        backends = [{"address": "10.0.1.1", "weight": 100}]
        health_check = {"type": "tcp", "tcp": {"port": 80}}
        member_map = json.dumps({"member-1111": "10.0.1.1"})
        draining_ids = json.dumps(["member-2222"])
        listener = FakeObj({
            "listener_id": listener_id,
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
        })
        self.mock_k8s.create_virtualip.side_effect = (
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            )
        )
        self.mock_k8s.get_virtualip.return_value = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {
                "address": "203.0.113.10",
                "port": 80,
                "protocol": "TCP",
                "encapType": "L3DSR",
                "dscp": 10,
                "backends": backends,
                "healthCheck": health_check,
            },
            {
                constants.ANNOTATION_LB_ID: lb_id,
                constants.ANNOTATION_LISTENER_ID: listener_id,
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
                constants.ANNOTATION_MEMBER_MAP: member_map,
                constants.ANNOTATION_DRAINING_MEMBER_IDS: draining_ids,
            },
        )

        self.driver.listener_create(listener)

        name, spec = self.mock_k8s.update_virtualip.call_args[0]
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(name, "octavia-bbbbbbbb-aaaaaaaa")
        self.assertEqual(spec["port"], 80)
        self.assertEqual(spec["backends"], backends)
        self.assertEqual(spec["healthCheck"], health_check)
        self.assertEqual(annotations[constants.ANNOTATION_POOL_ID], "pool-1111")
        self.assertEqual(annotations[constants.ANNOTATION_HM_ID], "hm-1111")
        self.assertEqual(
            annotations[constants.ANNOTATION_MEMBER_MAP], member_map
        )
        self.assertEqual(
            annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS],
            draining_ids,
        )

    def test_listener_create_conflict_restores_from_patched_virtualip(self):
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener = FakeObj({
            "listener_id": listener_id,
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
            "default_pool_id": "pool-1111",
        })
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            {
                constants.ANNOTATION_LB_ID: lb_id,
                constants.ANNOTATION_LISTENER_ID: listener_id,
            },
            resource_version="1",
        )
        patched_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "encapType": "L3DSR", "dscp": 10},
            {
                constants.ANNOTATION_LB_ID: lb_id,
                constants.ANNOTATION_LISTENER_ID: listener_id,
                constants.ANNOTATION_PROJECT_ID: "test-project",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
            resource_version="2",
        )
        restored_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "encapType": "L3DSR", "dscp": 10,
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            patched_vip["metadata"]["annotations"],
            resource_version="3",
        )
        self.mock_k8s.create_virtualip.side_effect = (
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            )
        )
        self.mock_k8s.get_virtualip.return_value = existing_vip
        self.mock_k8s.update_virtualip.side_effect = [
            patched_vip,
            restored_vip,
        ]
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": lb_id,
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }],
        })

        self.driver.listener_create(listener)

        self.assertEqual(self.mock_k8s.update_virtualip.call_count, 2)
        create_retry_call = self.mock_k8s.update_virtualip.call_args_list[0]
        self.assertIs(create_retry_call[1]["current"], existing_vip)
        self.assertEqual(create_retry_call[1]["resource_version"], "1")
        restore_call = self.mock_k8s.update_virtualip.call_args_list[1]
        self.assertIs(restore_call[1]["current"], patched_vip)
        self.assertEqual(restore_call[1]["resource_version"], "2")
        spec = restore_call[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 100,
        }])

    def test_listener_create_conflict_skips_restore_for_different_pool(self):
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener = FakeObj({
            "listener_id": listener_id,
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
            "default_pool_id": "pool-1111",
        })
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "encapType": "L3DSR", "dscp": 10},
            {
                constants.ANNOTATION_LB_ID: lb_id,
                constants.ANNOTATION_LISTENER_ID: listener_id,
                constants.ANNOTATION_POOL_ID: "pool-2222",
            },
            resource_version="1",
        )
        self.mock_k8s.create_virtualip.side_effect = (
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            )
        )
        self.mock_k8s.get_virtualip.return_value = existing_vip

        self.driver.listener_create(listener)

        self.mock_k8s.update_virtualip.assert_called_once()
        self.mock_driver_lib.get_pool.assert_not_called()
        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(annotations[constants.ANNOTATION_POOL_ID], "pool-2222")

    def test_listener_create_conflict_rejects_core_change_with_pool_state(self):
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener = FakeObj({
            "listener_id": listener_id,
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 8080,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
        })
        self.mock_k8s.create_virtualip.side_effect = (
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            )
        )
        self.mock_k8s.get_virtualip.return_value = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {
                "address": "203.0.113.10",
                "port": 80,
                "protocol": "TCP",
                "encapType": "L3DSR",
                "dscp": 10,
                "backends": [{"address": "10.0.1.1", "weight": 100}],
            },
            {
                constants.ANNOTATION_LB_ID: lb_id,
                constants.ANNOTATION_LISTENER_ID: listener_id,
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(listener)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_listener_create_rejects_conflicting_virtualip_owner(self):
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": "bbbbbbbb-1111-2222-3333-444444444444",
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
        })
        self.mock_k8s.create_virtualip.side_effect = (
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            )
        )
        self.mock_k8s.get_virtualip.return_value = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            {
                constants.ANNOTATION_LB_ID: "other-lb",
                constants.ANNOTATION_LISTENER_ID: "other-listener",
            },
        )

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(listener)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_listener_create_rejects_terminated_https(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": "bbbbbbbb-1111-2222-3333-444444444444",
            "protocol": "TERMINATED_HTTPS",
            "protocol_port": 443,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(listener)

        self.mock_k8s.create_virtualip.assert_not_called()

    def test_first_listener_uses_loadbalancer_create_vip(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        loadbalancer = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "203.0.113.10",
        })
        listener = FakeObj({
            "listener_id": listener_id,
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "project_id": "test-project",
        })

        self.mock_k8s.find_by_loadbalancer.return_value = []

        self.driver.loadbalancer_create(loadbalancer)
        self.driver.listener_create(listener)

        self.mock_k8s.create_virtualip.assert_called_once()
        spec = self.mock_k8s.create_virtualip.call_args[0][1]
        self.assertEqual(spec["address"], "203.0.113.10")
        self.mock_k8s.find_by_loadbalancer.assert_not_called()

    def test_listener_create_uses_loadbalancer_flavor(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        loadbalancer = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "203.0.113.10",
            "flavor": {"encap_type": "GRE4", "dscp": "20", "cluster_ref": "internal"},
        })
        listener = FakeObj({
            "listener_id": listener_id,
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "project_id": "test-project",
        })

        self.mock_k8s.find_by_loadbalancer.return_value = []

        self.driver.loadbalancer_create(loadbalancer)
        self.driver.listener_create(listener)

        self.mock_k8s.create_virtualip.assert_called_once()
        spec = self.mock_k8s.create_virtualip.call_args[0][1]
        self.assertEqual(spec["encapType"], "GRE4")
        self.assertEqual(spec["clusterRef"], "internal")
        self.assertNotIn("dscp", spec)

    def test_first_listener_can_fetch_vip_from_octavia_loadbalancer(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "project_id": "test-project",
        })

        self.mock_k8s.find_by_loadbalancer.return_value = []
        self.mock_driver_lib.get_loadbalancer.return_value = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "203.0.113.10",
        })

        self.driver.listener_create(listener)

        self.mock_driver_lib.get_loadbalancer.assert_called_once_with(lb_id)
        self.mock_k8s.create_virtualip.assert_called_once()
        spec = self.mock_k8s.create_virtualip.call_args[0][1]
        self.assertEqual(spec["address"], "203.0.113.10")

    def test_first_listener_fetches_loadbalancer_flavor(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "project_id": "test-project",
        })

        self.mock_k8s.find_by_loadbalancer.return_value = []
        self.mock_driver_lib.get_loadbalancer.return_value = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "203.0.113.10",
            "flavor": {
                "flavor_data": json.dumps({
                    "encap_type": "L3DSR",
                    "dscp": "22",
                }),
            },
        })

        self.driver.listener_create(listener)

        self.mock_driver_lib.get_loadbalancer.assert_called_once_with(lb_id)
        self.mock_k8s.create_virtualip.assert_called_once()
        spec = self.mock_k8s.create_virtualip.call_args[0][1]
        self.assertEqual(spec["encapType"], "L3DSR")
        self.assertEqual(spec["dscp"], 22)

    def test_listener_create_rejects_unknown_flavor_metadata(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener = FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "project_id": "test-project",
        })

        self.mock_k8s.find_by_loadbalancer.return_value = []
        self.mock_driver_lib.get_loadbalancer.return_value = FakeObj({
            "loadbalancer_id": lb_id,
            "vip_address": "203.0.113.10",
            "flavor": {
                "flavor_data": json.dumps({
                    "encap_type": "L3DSR",
                    "encapType": "GRE4",
                }),
            },
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(listener)

        self.mock_k8s.create_virtualip.assert_not_called()

    def test_pool_create_without_listener_does_not_associate_single_lb_vip(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [existing_vip]

        self.driver.pool_create(FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": "lb-1111",
        }))

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_pool_create_without_listener_does_not_attach_later_listener(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        self.mock_k8s.find_by_loadbalancer.return_value = []

        self.driver.pool_create(FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": lb_id,
        }))

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": lb_id,
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])

        self.mock_k8s.create_virtualip.reset_mock()
        self.driver.listener_create(FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
        }))

        annotations = self.mock_k8s.create_virtualip.call_args[1]["annotations"]
        self.assertNotIn(constants.ANNOTATION_POOL_ID, annotations)

    def test_pool_create_with_missing_listener_virtualip_reports_error(self):
        self.mock_k8s.find_by_listener.return_value = None

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.pool_create(FakeObj({
                "pool_id": "pool-1111",
                "loadbalancer_id": "lb-1111",
                "listener_id": "listener-1111",
            }))

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ERROR",
        }])

    def test_listener_create_restores_explicit_default_pool_members(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": lb_id,
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }],
        })

        self.driver.listener_create(FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "default_pool_id": "pool-1111",
        }))

        annotations = self.mock_k8s.create_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            annotations[constants.ANNOTATION_POOL_ID], "pool-1111"
        )
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 100,
        }])

    def test_listener_create_restores_explicit_default_pool_health_monitor(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": lb_id,
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }],
            "healthmonitor": {
                "healthmonitor_id": "hm-1111",
                "pool_id": "pool-1111",
                "type": "HTTP",
                "delay": 10,
                "timeout": 5,
                "max_retries": 3,
                "max_retries_down": 2,
                "url_path": "/healthz",
                "expected_codes": "200",
            },
        })

        self.driver.listener_create(FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "default_pool_id": "pool-1111",
        }))

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["healthCheck"]["type"], "http")
        self.assertEqual(spec["healthCheck"]["http"]["port"], 80)
        self.assertEqual(spec["healthCheck"]["http"]["path"], "/healthz")
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(annotations[constants.ANNOTATION_HM_ID], "hm-1111")

    def test_listener_create_restores_octavia_pool_model_details(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        self.mock_driver_lib.get_pool.return_value = octavia_data_models.Pool(
            pool_id="pool-1111",
            loadbalancer_id=lb_id,
            listener_id="aaaaaaaa-1111-2222-3333-444444444444",
            members=[
                octavia_data_models.Member(
                    member_id="member-1111",
                    address="10.0.1.1",
                    protocol_port=80,
                    weight=100,
                ),
            ],
            healthmonitor=octavia_data_models.HealthMonitor(
                healthmonitor_id="hm-1111",
                pool_id="pool-1111",
                type="HTTP",
                delay=10,
                timeout=5,
                max_retries=3,
                max_retries_down=2,
                url_path="/healthz",
                expected_codes="200",
            ),
        )

        self.driver.listener_create(FakeObj({
            "listener_id": "aaaaaaaa-1111-2222-3333-444444444444",
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "default_pool_id": "pool-1111",
        }))

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 100,
        }])
        self.assertEqual(spec["healthCheck"]["type"], "http")
        self.assertEqual(spec["healthCheck"]["http"]["port"], 80)
        self.assertEqual(spec["healthCheck"]["http"]["path"], "/healthz")
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(annotations[constants.ANNOTATION_HM_ID], "hm-1111")

    def test_restore_backends_aborts_on_member_fetch_error(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": ["member-1111"],
        })
        self.mock_driver_lib.get_member.side_effect = RuntimeError(
            "octavia unavailable"
        )

        with mock.patch("octavia_arca_driver.driver.LOG.exception"), self.assertRaises(RuntimeError):
            self.driver._restore_virtualip_backends([existing_vip])

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_restore_backends_aborts_on_health_monitor_fetch_error(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "healthCheck": {"type": "tcp", "tcp": {"port": 80}}},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
            },
        )
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [],
            "healthmonitor_id": "hm-1111",
        })
        self.mock_driver_lib.get_healthmonitor.side_effect = RuntimeError(
            "octavia unavailable"
        )

        with mock.patch("octavia_arca_driver.driver.LOG.exception"), self.assertRaises(RuntimeError):
            self.driver._restore_virtualip_backends([existing_vip])

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_listener_create_cleans_up_virtualip_when_restore_fails(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": lb_id,
            "healthmonitor_id": "hm-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
                "backup": True,
            }],
        })

        with mock.patch("octavia_arca_driver.driver.LOG.exception"), self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(FakeObj({
                "listener_id": listener_id,
                "loadbalancer_id": lb_id,
                "protocol": "TCP",
                "protocol_port": 80,
                "vip_address": "203.0.113.10",
                "default_pool_id": "pool-1111",
            }))

        self.mock_k8s.create_virtualip.assert_called_once()
        self.mock_k8s.delete_virtualip.assert_called_once_with(
            "octavia-bbbbbbbb-aaaaaaaa"
        )
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["listeners"], [{
            "id": listener_id,
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "ERROR",
        }])

    def test_listener_create_keeps_existing_virtualip_when_restore_fails(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        self.mock_k8s.create_virtualip.side_effect = (
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            )
        )
        self.mock_k8s.get_virtualip.return_value = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            {
                constants.ANNOTATION_LB_ID: lb_id,
                constants.ANNOTATION_LISTENER_ID: listener_id,
            },
        )
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": lb_id,
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
                "backup": True,
            }],
        })

        with mock.patch("octavia_arca_driver.driver.LOG.exception"), self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_create(FakeObj({
                "listener_id": listener_id,
                "loadbalancer_id": lb_id,
                "protocol": "TCP",
                "protocol_port": 80,
                "vip_address": "203.0.113.10",
                "default_pool_id": "pool-1111",
            }))

        self.mock_k8s.delete_virtualip.assert_not_called()

    def test_loadbalancer_update_reports_active_status(self):
        lb_id = "lb-1111"
        self.mock_k8s.find_by_loadbalancer.return_value = []

        self.driver.loadbalancer_update(FakeObj({}), FakeObj({
            "loadbalancer_id": lb_id,
            "name": "renamed",
        }))

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": lb_id,
            "provisioning_status": "ACTIVE",
        }])

    def test_loadbalancer_update_rejects_invalid_vip_address(self):
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.loadbalancer_update(FakeObj({}), FakeObj({
                "loadbalancer_id": "lb-1111",
                "vip_address": "not-an-ip",
            }))

        self.mock_k8s.find_by_loadbalancer.assert_not_called()
        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_loadbalancer_update_disabled_records_admin_state(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [existing_vip]

        self.driver.loadbalancer_update(FakeObj({}), FakeObj({
            "loadbalancer_id": "lb-1111",
            "admin_state_up": False,
        }))

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            annotations[constants.ANNOTATION_LB_ADMIN_STATE_UP], "false"
        )

    def test_loadbalancer_update_enabled_restores_backends(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [existing_vip]
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "monitor_address": "192.0.2.10",
                "protocol_port": 80,
                "weight": 100,
            }],
        })

        self.driver.loadbalancer_update(FakeObj({}), FakeObj({
            "loadbalancer_id": "lb-1111",
            "admin_state_up": True,
        }))

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "monitorAddress": "192.0.2.10",
            "weight": 100,
        }])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            annotations[constants.ANNOTATION_LB_ADMIN_STATE_UP], "true"
        )
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {"member-1111": "10.0.1.1"},
        )
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_loadbalancer_update_enabled_marks_disabled_members_draining(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [existing_vip]
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
                "admin_state_up": False,
            }],
        })

        self.driver.loadbalancer_update(FakeObj({}), FakeObj({
            "loadbalancer_id": "lb-1111",
            "admin_state_up": True,
        }))

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {"member-1111": "10.0.1.1"},
        )
        self.assertEqual(
            json.loads(
                annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS]
            ),
            ["member-1111"],
        )

    def test_loadbalancer_update_enabled_honors_disabled_listener(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_LISTENER_ADMIN_STATE_UP: "false",
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [existing_vip]
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }],
        })

        self.driver.loadbalancer_update(FakeObj({}), FakeObj({
            "loadbalancer_id": "lb-1111",
            "admin_state_up": True,
        }))

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            annotations[constants.ANNOTATION_LB_ADMIN_STATE_UP], "true"
        )
        self.assertEqual(
            annotations[constants.ANNOTATION_LISTENER_ADMIN_STATE_UP], "false"
        )

    def test_loadbalancer_update_enabled_rejects_backup_member(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [existing_vip]
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "healthmonitor_id": "hm-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
                "backup": True,
            }],
        })

        with mock.patch("octavia_arca_driver.driver.LOG.exception"), self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.loadbalancer_update(FakeObj({}), FakeObj({
                "loadbalancer_id": "lb-1111",
                "admin_state_up": True,
            }))

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "ERROR",
        }])

    def test_loadbalancer_update_enabled_preserves_vip_on_pool_fetch_error(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}],
             "healthCheck": {"type": "tcp", "tcp": {"port": 80}}},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [existing_vip]
        self.mock_driver_lib.get_pool.side_effect = RuntimeError(
            "octavia unavailable"
        )

        with mock.patch("octavia_arca_driver.driver.LOG.exception"), self.assertRaises(RuntimeError):
            self.driver.loadbalancer_update(FakeObj({}), FakeObj({
                "loadbalancer_id": "lb-1111",
                "admin_state_up": True,
            }))

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ERROR",
        }])

    def test_listener_update_enabled_restores_backends(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }],
        })

        self.driver.listener_update(FakeObj({}), FakeObj({
            "listener_id": "listener-1111",
            "admin_state_up": True,
        }))

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 100,
        }])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            annotations[constants.ANNOTATION_LISTENER_ADMIN_STATE_UP], "true"
        )
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_listener_update_rejects_invalid_protocol_port(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_update(FakeObj({}), FakeObj({
                "listener_id": "listener-1111",
                "protocol_port": 70000,
            }))

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_listener_update_missing_virtualip_reports_error(self):
        self.mock_k8s.find_by_listener.return_value = None

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_update(FakeObj({}), FakeObj({
                "listener_id": "listener-1111",
                "loadbalancer_id": "lb-1111",
            }))

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ERROR",
        }])

    def test_listener_update_disabled_records_admin_state(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip

        self.driver.listener_update(FakeObj({}), FakeObj({
            "listener_id": "listener-1111",
            "admin_state_up": False,
        }))

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            annotations[constants.ANNOTATION_LISTENER_ADMIN_STATE_UP], "false"
        )

    def test_listener_update_default_pool_restores_backends(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": "lb-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }],
        })

        self.driver.listener_update(FakeObj({}), FakeObj({
            "listener_id": "listener-1111",
            "default_pool_id": "pool-1111",
        }))

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 100,
        }])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            annotations[constants.ANNOTATION_POOL_ID], "pool-1111"
        )

    def test_listener_update_default_pool_none_detaches_pool(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {
                "address": "203.0.113.10",
                "port": 80,
                "protocol": "TCP",
                "backends": [{"address": "10.0.1.1", "weight": 100}],
                "healthCheck": {
                    "type": "http",
                    "intervalSeconds": 10,
                    "timeoutSeconds": 5,
                    "riseCount": 3,
                    "fallCount": 2,
                    "http": {"port": 80, "path": "/healthz"},
                },
            },
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
                constants.ANNOTATION_DRAINING_MEMBER_IDS: json.dumps([
                    "member-2222",
                ]),
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip

        self.driver.listener_update(FakeObj({}), FakeObj({
            "listener_id": "listener-1111",
            "default_pool_id": None,
        }))

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        self.assertNotIn("healthCheck", spec)
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertNotIn(constants.ANNOTATION_POOL_ID, annotations)
        self.assertNotIn(constants.ANNOTATION_HM_ID, annotations)
        self.assertNotIn(constants.ANNOTATION_MEMBER_MAP, annotations)
        self.assertNotIn(
            constants.ANNOTATION_DRAINING_MEMBER_IDS, annotations
        )
        self.mock_driver_lib.get_pool.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_listener_update_default_pool_none_patch_clears_annotations(self):
        class FakeCustomObjectsApi:
            def __init__(self):
                self.patch_body = None

            def patch_namespaced_custom_object(self, **kwargs):
                self.patch_body = kwargs["body"]
                return self.patch_body

        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {
                "address": "203.0.113.10",
                "port": 80,
                "protocol": "TCP",
                "backends": [{"address": "10.0.1.1", "weight": 100}],
                "healthCheck": {"type": "tcp", "tcp": {"port": 80}},
            },
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
                constants.ANNOTATION_DRAINING_MEMBER_IDS: json.dumps([
                    "member-2222",
                ]),
            },
        )
        api = FakeCustomObjectsApi()
        client = VirtualIPClient.__new__(VirtualIPClient)
        client._namespace = "arca-lb-system"
        client._api = api
        client.find_by_listener = lambda _listener_id: existing_vip
        self.driver._k8s = client

        self.driver.listener_update(FakeObj({}), FakeObj({
            "listener_id": "listener-1111",
            "default_pool_id": None,
        }))

        patch = api.patch_body
        self.assertEqual(patch["spec"]["backends"], [])
        self.assertIsNone(patch["spec"]["healthCheck"])
        annotations = patch["metadata"]["annotations"]
        self.assertIsNone(annotations[constants.ANNOTATION_POOL_ID])
        self.assertIsNone(annotations[constants.ANNOTATION_HM_ID])
        self.assertIsNone(annotations[constants.ANNOTATION_MEMBER_MAP])
        self.assertIsNone(
            annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS]
        )

    def test_listener_update_port_revalidates_existing_pool_members(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }],
        })

        with mock.patch("octavia_arca_driver.driver.LOG.exception"), self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_update(FakeObj({}), FakeObj({
                "listener_id": "listener-1111",
                "protocol_port": 443,
            }))

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "ERROR",
        }])

    def test_listener_update_port_restores_pool_after_conflict(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        refreshed_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip
        self.mock_k8s.get_virtualip.return_value = refreshed_vip
        self.mock_k8s.update_virtualip.side_effect = [
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            ),
            None,
        ]
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 443,
                "weight": 100,
            }],
        })

        self.driver.listener_update(FakeObj({}), FakeObj({
            "listener_id": "listener-1111",
            "protocol_port": 443,
        }))

        self.assertEqual(self.mock_k8s.update_virtualip.call_count, 2)
        second_call = self.mock_k8s.update_virtualip.call_args_list[1]
        spec = second_call[0][1]
        self.assertEqual(spec["port"], 443)
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 100,
        }])
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_listener_update_restore_failure_reports_dependents_error(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": "lb-1111",
            "healthmonitor_id": "hm-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
                "backup": True,
            }],
        })

        with mock.patch("octavia_arca_driver.driver.LOG.exception"), self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_update(FakeObj({}), FakeObj({
                "listener_id": "listener-1111",
                "default_pool_id": "pool-1111",
            }))

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "ERROR",
        }])

    def test_listener_update_rejects_terminated_https(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.listener_update(FakeObj({}), FakeObj({
                "listener_id": "listener-1111",
                "protocol": "TERMINATED_HTTPS",
            }))

        self.mock_k8s.update_virtualip.assert_not_called()
        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_member_create_adds_backend(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "monitor_address": "192.0.2.10",
            "protocol_port": 80,
            "weight": 100,
        })
        self.driver.member_create(member)

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(len(spec["backends"]), 1)
        self.assertEqual(spec["backends"][0]["address"], "10.0.1.1")
        self.assertEqual(
            spec["backends"][0]["monitorAddress"], "192.0.2.10"
        )
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {"member-1111": "10.0.1.1"},
        )

    def test_member_create_reports_active_status(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 100,
        })
        self.driver.member_create(member)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_member_create_retries_conflict_with_latest_backends(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
            resource_version="1",
        )
        latest_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [
                 {"address": "10.0.1.1", "weight": 100},
                 {"address": "10.0.1.9", "weight": 100},
             ]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                    "member-9999": "10.0.1.9",
                }),
            },
            resource_version="2",
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_k8s.get_virtualip.return_value = latest_vip
        self.mock_k8s.update_virtualip.side_effect = [
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            ),
            {"ok": True},
        ]

        member = FakeObj({
            "member_id": "member-2222",
            "pool_id": "pool-1111",
            "address": "10.0.1.2",
            "protocol_port": 80,
            "weight": 100,
        })
        self.driver.member_create(member)

        self.assertEqual(self.mock_k8s.update_virtualip.call_count, 2)
        second_call = self.mock_k8s.update_virtualip.call_args_list[1]
        spec = second_call[0][1]
        self.assertEqual(
            sorted(b["address"] for b in spec["backends"]),
            ["10.0.1.1", "10.0.1.2", "10.0.1.9"],
        )
        annotations = second_call[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {
                "member-1111": "10.0.1.1",
                "member-2222": "10.0.1.2",
                "member-9999": "10.0.1.9",
            },
        )
        self.assertEqual(second_call[1]["resource_version"], "2")

    def test_member_create_skips_conflict_retry_when_pool_changed(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
            resource_version="1",
        )
        latest_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.9.9", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-2222"},
            resource_version="2",
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_k8s.get_virtualip.return_value = latest_vip
        self.mock_k8s.update_virtualip.side_effect = [
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            ),
        ]

        member = FakeObj({
            "member_id": "member-2222",
            "pool_id": "pool-1111",
            "address": "10.0.1.2",
            "protocol_port": 80,
            "weight": 100,
        })
        self.driver.member_create(member)

        self.assertEqual(self.mock_k8s.update_virtualip.call_count, 1)

    def test_member_create_weight_zero_marks_draining(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 0,
        })
        self.driver.member_create(member)

        self.mock_k8s.update_virtualip.assert_called_once()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {"member-1111": "10.0.1.1"},
        )
        self.assertEqual(
            json.loads(
                annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS]
            ),
            ["member-1111"],
        )

    def test_member_create_admin_state_down_marks_draining(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 100,
            "admin_state_up": False,
        })
        self.driver.member_create(member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {"member-1111": "10.0.1.1"},
        )
        self.assertEqual(
            json.loads(
                annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS]
            ),
            ["member-1111"],
        )

    def test_member_create_propagates_positive_weight(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 50,
        })
        self.driver.member_create(member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 50,
        }])

    def test_member_create_keeps_backends_empty_when_lb_disabled(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_LB_ADMIN_STATE_UP: "false",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 50,
        })
        self.driver.member_create(member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {"member-1111": "10.0.1.1"},
        )
        self.assertNotIn(
            constants.ANNOTATION_DRAINING_MEMBER_IDS, annotations
        )

    def test_member_create_defaults_weight_to_one(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
        })
        self.driver.member_create(member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 1,
        }])

    def test_member_create_for_deferred_pool_reports_active(self):
        self.mock_k8s.find_by_pool.return_value = None
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": "lb-1111",
            "members": [],
        })

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 100,
        })
        self.driver.member_create(member)

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_member_create_refreshes_existing_health_check_port(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [],
             "healthCheck": {
                 "type": "http",
                 "intervalSeconds": 10,
                 "timeoutSeconds": 5,
                 "riseCount": 3,
                 "fallCount": 2,
                 "http": {"port": 80, "path": "/healthz"},
             }},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "monitor_port": 8080,
            "weight": 100,
        })
        self.driver.member_create(member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["healthCheck"]["http"]["port"], 8080)

    def test_member_create_rejects_protocol_port_mismatch(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 8080,
            "weight": 100,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_create(member)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_create_rejects_invalid_address(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "not-an-ip",
            "protocol_port": 80,
            "weight": 100,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_create(member)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_create_rejects_address_family_for_encap(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "encapType": "L3DSR", "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "2001:db8::20",
            "protocol_port": 80,
            "weight": 100,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_create(member)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_create_rejects_invalid_monitor_address(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "monitor_address": "not-an-ip",
            "protocol_port": 80,
            "weight": 100,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_create(member)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_create_rejects_backup_member(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 100,
            "backup": True,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_create(member)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_delete_removes_backend(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100},
                          {"address": "10.0.1.2", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
        })
        self.driver.member_delete(member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(len(spec["backends"]), 1)
        self.assertEqual(spec["backends"][0]["address"], "10.0.1.2")

    def test_member_delete_resolves_address_from_member_map(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100},
                          {"address": "10.0.1.2", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                    "member-2222": "10.0.1.2",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "protocol_port": 80,
        })
        self.driver.member_delete(member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.2",
            "weight": 100,
        }])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {"member-2222": "10.0.1.2"},
        )
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "DELETED",
        }])

    def test_member_delete_fetches_address_when_member_map_missing(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100},
                          {"address": "10.0.1.2", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_member.return_value = FakeObj({
            "member_id": "member-1111",
            "address": "10.0.1.1",
        })

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "protocol_port": 80,
        })
        self.driver.member_delete(member)

        self.mock_driver_lib.get_member.assert_called_once_with("member-1111")
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.2",
            "weight": 100,
        }])
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "DELETED",
        }])

    def test_member_delete_rejects_unresolved_member_address(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_member.return_value = None

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "protocol_port": 80,
        })
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_delete(member)

        self.mock_k8s.update_virtualip.assert_not_called()
        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_member_delete_reports_deleted_status(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
        })
        self.driver.member_delete(member)

        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertNotIn(constants.ANNOTATION_MEMBER_MAP, annotations)
        self.assertNotIn(
            constants.ANNOTATION_DRAINING_MEMBER_IDS, annotations
        )
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "DELETED",
        }])

    def test_member_delete_reports_status_when_pool_retry_skips(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-2222",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
        })
        self.driver.member_delete(member)

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "DELETED",
        }])

    def test_member_delete_without_associated_virtualip_reports_deleted(self):
        self.mock_k8s.find_by_pool.return_value = None
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": "lb-1111",
            "listener_id": "listener-1111",
        })

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
        })
        self.driver.member_delete(member)

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "DELETED",
        }])

    def test_member_update_without_associated_virtualip_raises(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        self.mock_k8s.find_by_pool.return_value = None
        self.mock_driver_lib.get_pool.return_value = None

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_update(FakeObj({}), member)

        self.mock_k8s.update_virtualip.assert_not_called()
        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_member_update_weight_zero_removes_backend(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 0,
        })
        self.driver.member_update(FakeObj({}), member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(
                annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS]
            ),
            ["member-1111"],
        )

    def test_member_update_admin_state_down_removes_backend(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 100,
            "admin_state_up": False,
        })
        self.driver.member_update(FakeObj({}), member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(
                annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS]
            ),
            ["member-1111"],
        )

    def test_member_update_positive_weight_clears_draining(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
                constants.ANNOTATION_DRAINING_MEMBER_IDS: json.dumps([
                    "member-1111",
                ]),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 25,
        })
        self.driver.member_update(FakeObj({}), member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 25,
        }])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertNotIn(
            constants.ANNOTATION_DRAINING_MEMBER_IDS, annotations
        )

    def test_member_update_merges_sparse_update_with_old_member(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        old_member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 100,
            "admin_state_up": True,
            "backup": False,
        })
        new_member = FakeObj({
            "member_id": "member-1111",
            "weight": 25,
        })
        self.driver.member_update(old_member, new_member)

        self.mock_driver_lib.get_member.assert_not_called()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 25,
        }])

    def test_member_update_fetches_missing_member_detail(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_member.return_value = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 100,
            "admin_state_up": True,
            "backup": False,
        })

        new_member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "weight": 25,
        })
        self.driver.member_update(FakeObj({}), new_member)

        self.mock_driver_lib.get_member.assert_called_once_with("member-1111")
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 25,
        }])

    def test_member_update_keeps_backends_empty_when_listener_disabled(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
                constants.ANNOTATION_LISTENER_ADMIN_STATE_UP: "false",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 50,
        })
        self.driver.member_update(FakeObj({}), member)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {"member-1111": "10.0.1.1"},
        )
        self.assertNotIn(
            constants.ANNOTATION_DRAINING_MEMBER_IDS, annotations
        )

    def test_member_update_reports_active_status(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 25,
        })
        self.driver.member_update(FakeObj({}), member)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_member_update_rejects_protocol_port_mismatch(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 8080,
            "weight": 50,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_update(FakeObj({}), member)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_update_rejects_invalid_address(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "not-an-ip",
            "protocol_port": 80,
            "weight": 50,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_update(FakeObj({}), member)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_update_rejects_backup_member(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        member = FakeObj({
            "member_id": "member-1111",
            "pool_id": "pool-1111",
            "address": "10.0.1.1",
            "protocol_port": 80,
            "weight": 50,
            "backup": True,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_update(FakeObj({}), member)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_batch_update_rejects_protocol_port_mismatch(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }),
            FakeObj({
                "member_id": "member-2222",
                "pool_id": "pool-1111",
                "address": "10.0.1.2",
                "protocol_port": 8080,
                "weight": 100,
            }),
        ]

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_batch_update("pool-1111", members)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_batch_update_rejects_invalid_address(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "not-an-ip",
                "protocol_port": 80,
                "weight": 100,
            })
        ]

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_batch_update("pool-1111", members)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_batch_update_rejects_backup_member(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }),
            FakeObj({
                "member_id": "member-2222",
                "pool_id": "pool-1111",
                "address": "10.0.1.2",
                "protocol_port": 80,
                "weight": 100,
                "backup": True,
            }),
        ]

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.member_batch_update("pool-1111", members)

        self.mock_k8s.update_virtualip.assert_not_called()

    def test_member_batch_update_preserves_monitor_address(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "10.0.1.1",
                "monitor_address": "192.0.2.10",
                "protocol_port": 80,
                "weight": 100,
            }),
        ]

        self.driver.member_batch_update("pool-1111", members)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "monitorAddress": "192.0.2.10",
            "weight": 100,
        }])

    def test_member_batch_update_reports_active_statuses(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }),
            FakeObj({
                "member_id": "member-2222",
                "pool_id": "pool-1111",
                "address": "10.0.1.2",
                "protocol_port": 80,
                "weight": 100,
            }),
        ]

        self.driver.member_batch_update("pool-1111", members)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["members"], [
            {
                "id": "member-1111",
                "provisioning_status": "ACTIVE",
            },
            {
                "id": "member-2222",
                "provisioning_status": "ACTIVE",
            },
        ])

    def test_member_batch_update_keeps_draining_members_out_of_backends(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 0,
            }),
            FakeObj({
                "member_id": "member-2222",
                "pool_id": "pool-1111",
                "address": "10.0.1.2",
                "protocol_port": 80,
                "weight": 75,
            }),
        ]

        self.driver.member_batch_update("pool-1111", members)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.2",
            "weight": 75,
        }])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {
                "member-1111": "10.0.1.1",
                "member-2222": "10.0.1.2",
            },
        )
        self.assertEqual(
            json.loads(
                annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS]
            ),
            ["member-1111"],
        )

    def test_member_batch_update_keeps_backends_empty_when_lb_disabled(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_LB_ADMIN_STATE_UP: "false",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 50,
            }),
            FakeObj({
                "member_id": "member-2222",
                "pool_id": "pool-1111",
                "address": "10.0.1.2",
                "protocol_port": 80,
                "weight": 75,
            }),
        ]

        self.driver.member_batch_update("pool-1111", members)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(annotations[constants.ANNOTATION_MEMBER_MAP]),
            {
                "member-1111": "10.0.1.1",
                "member-2222": "10.0.1.2",
            },
        )
        self.assertNotIn(
            constants.ANNOTATION_DRAINING_MEMBER_IDS, annotations
        )

    def test_member_batch_update_marks_disabled_members_draining(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": []},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
                "admin_state_up": False,
            }),
            FakeObj({
                "member_id": "member-2222",
                "pool_id": "pool-1111",
                "address": "10.0.1.2",
                "protocol_port": 80,
                "weight": 75,
                "admin_state_up": True,
            }),
        ]

        self.driver.member_batch_update("pool-1111", members)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.2",
            "weight": 75,
        }])
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertEqual(
            json.loads(
                annotations[constants.ANNOTATION_DRAINING_MEMBER_IDS]
            ),
            ["member-1111"],
        )

    def test_member_batch_update_ignores_stale_pool_members_for_hc_port(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {
                "address": "203.0.113.10",
                "port": 80,
                "protocol": "TCP",
                "backends": [],
                "healthCheck": {"type": "tcp", "tcp": {"port": 8080}},
            },
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "stale-member",
                "address": "10.0.1.99",
                "protocol_port": 8080,
                "weight": 100,
            }],
        })

        members = [
            FakeObj({
                "member_id": "member-1111",
                "pool_id": "pool-1111",
                "address": "10.0.1.1",
                "protocol_port": 80,
                "weight": 100,
            }),
        ]

        self.driver.member_batch_update("pool-1111", members)

        self.mock_driver_lib.get_pool.assert_not_called()
        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["healthCheck"]["tcp"]["port"], 80)
        self.assertEqual(spec["backends"], [{
            "address": "10.0.1.1",
            "weight": 100,
        }])

    def test_loadbalancer_delete_cascade_removes_all_vips(self):
        lb_id = "lb-1111"
        vips = [
            _make_vip(
                "octavia-bbbbbbbb-aaaaaaaa",
                {"address": "203.0.113.10", "port": 80},
                annotations={
                    constants.ANNOTATION_LB_ID: lb_id,
                    constants.ANNOTATION_LISTENER_ID: "listener-1111",
                    constants.ANNOTATION_POOL_ID: "pool-1111",
                    constants.ANNOTATION_HM_ID: "hm-1111",
                    constants.ANNOTATION_MEMBER_MAP: json.dumps({
                        "member-1111": "10.0.1.1",
                    }),
                },
            ),
            _make_vip(
                "octavia-bbbbbbbb-cccccccc",
                {"address": "203.0.113.10", "port": 443},
                annotations={
                    constants.ANNOTATION_LB_ID: lb_id,
                    constants.ANNOTATION_LISTENER_ID: "listener-2222",
                    constants.ANNOTATION_POOL_ID: "pool-2222",
                    constants.ANNOTATION_MEMBER_MAP: json.dumps({
                        "member-2222": "10.0.2.1",
                    }),
                },
            ),
        ]
        self.mock_k8s.find_by_loadbalancer.return_value = vips

        lb = FakeObj({"loadbalancer_id": lb_id})
        self.driver.loadbalancer_delete(lb, cascade=True)

        self.assertEqual(self.mock_k8s.delete_virtualip.call_count, 2)
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": lb_id,
            "provisioning_status": "DELETED",
        }])
        self.assertEqual(status["listeners"], [
            {"id": "listener-1111", "provisioning_status": "DELETED"},
            {"id": "listener-2222", "provisioning_status": "DELETED"},
        ])
        self.assertEqual(status["pools"], [
            {"id": "pool-1111", "provisioning_status": "DELETED"},
            {"id": "pool-2222", "provisioning_status": "DELETED"},
        ])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "DELETED",
        }])
        self.assertEqual(status["members"], [
            {"id": "member-1111", "provisioning_status": "DELETED"},
            {"id": "member-2222", "provisioning_status": "DELETED"},
        ])

    def test_loadbalancer_delete_non_cascade_refuses_attached_vips(self):
        lb_id = "lb-1111"
        vips = [
            _make_vip(
                "octavia-bbbbbbbb-aaaaaaaa",
                {"address": "203.0.113.10", "port": 80},
                annotations={
                    constants.ANNOTATION_LB_ID: lb_id,
                    constants.ANNOTATION_LISTENER_ID: "listener-1111",
                },
            ),
        ]
        self.mock_k8s.find_by_loadbalancer.return_value = vips

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.loadbalancer_delete(
                FakeObj({"loadbalancer_id": lb_id}),
                cascade=False,
            )

        self.mock_k8s.delete_virtualip.assert_not_called()
        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_listener_delete_reports_deleted_status(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_listener.return_value = existing_vip

        self.driver.listener_delete(FakeObj({
            "listener_id": "listener-1111",
        }))

        self.mock_k8s.delete_virtualip.assert_called_once_with(
            "octavia-bbbbbbbb-aaaaaaaa"
        )
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "DELETED",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "DELETED",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "DELETED",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "DELETED",
        }])

    def test_pool_delete_reports_deleted_status(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80,
             "backends": [{"address": "10.0.1.1", "weight": 100}],
             "healthCheck": {"type": "tcp", "tcp": {"port": 80}}},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        self.driver.pool_delete(FakeObj({"pool_id": "pool-1111"}))

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["backends"], [])
        self.assertNotIn("healthCheck", spec)
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertNotIn(constants.ANNOTATION_POOL_ID, annotations)
        self.assertNotIn(constants.ANNOTATION_HM_ID, annotations)
        self.assertNotIn(constants.ANNOTATION_MEMBER_MAP, annotations)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "DELETED",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "DELETED",
        }])
        self.assertEqual(status["members"], [{
            "id": "member-1111",
            "provisioning_status": "DELETED",
        }])

    def test_pool_delete_skips_conflict_retry_when_pool_changed(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80,
             "backends": [{"address": "10.0.1.1", "weight": 100}],
             "healthCheck": {"type": "tcp", "tcp": {"port": 80}}},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                }),
            },
            resource_version="1",
        )
        latest_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80,
             "backends": [{"address": "10.0.2.2", "weight": 100}],
             "healthCheck": {"type": "tcp", "tcp": {"port": 80}}},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-2222",
                constants.ANNOTATION_HM_ID: "hm-2222",
            },
            resource_version="2",
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_k8s.get_virtualip.return_value = latest_vip
        self.mock_k8s.update_virtualip.side_effect = [
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            ),
        ]

        self.driver.pool_delete(FakeObj({"pool_id": "pool-1111"}))

        self.assertEqual(self.mock_k8s.update_virtualip.call_count, 1)
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "DELETED",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "DELETED",
        }])

    def test_health_monitor_delete_reports_deleted_status(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80,
             "healthCheck": {"type": "tcp", "tcp": {"port": 80}}},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        self.driver.health_monitor_delete(FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
        }))

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertNotIn("healthCheck", spec)
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "DELETED",
        }])

    def test_pool_update_reports_active_status(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        self.driver.pool_update(FakeObj({}), FakeObj({
            "pool_id": "pool-1111",
            "lb_algorithm": "ROUND_ROBIN",
        }))

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_health_monitor_create(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "http_method": "GET",
            "url_path": "/healthz",
            "expected_codes": "200",
        })
        self.driver.health_monitor_create(hm)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertIn("healthCheck", spec)
        self.assertEqual(spec["healthCheck"]["type"], "http")
        self.assertEqual(spec["healthCheck"]["http"]["port"], 80)
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_health_monitor_create_deferred_for_listener_less_pool(self):
        self.mock_k8s.find_by_pool.return_value = None
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": "lb-1111",
            "members": [],
        })

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "url_path": "/healthz",
        })
        self.driver.health_monitor_create(hm)

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_health_monitor_update_restores_annotation(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "http_method": "GET",
            "url_path": "/healthz",
            "expected_codes": "200",
        })
        self.driver.health_monitor_update(FakeObj({}), hm)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        annotations = self.mock_k8s.update_virtualip.call_args[1]["annotations"]
        self.assertIn("healthCheck", spec)
        self.assertEqual(spec["healthCheck"]["type"], "http")
        self.assertEqual(annotations[constants.ANNOTATION_HM_ID], "hm-1111")
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "ACTIVE",
        }])

    def test_health_monitor_update_retries_conflict_with_latest_spec(self):
        stale_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
            resource_version="1",
        )
        latest_backends = [
            {"address": "10.0.1.1", "weight": 100},
            {"address": "10.0.1.2", "weight": 50},
        ]
        latest_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": latest_backends},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
            resource_version="2",
        )
        self.mock_k8s.find_by_pool.return_value = stale_vip
        self.mock_k8s.get_virtualip.return_value = latest_vip
        self.mock_k8s.update_virtualip.side_effect = [
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            ),
            None,
        ]

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "http_method": "GET",
            "url_path": "/healthz",
            "expected_codes": "200",
        })
        self.driver.health_monitor_update(FakeObj({}), hm)

        self.assertEqual(self.mock_k8s.update_virtualip.call_count, 2)
        second_call = self.mock_k8s.update_virtualip.call_args_list[1]
        spec = second_call[0][1]
        annotations = second_call[1]["annotations"]
        self.assertEqual(spec["backends"], latest_backends)
        self.assertEqual(spec["healthCheck"]["type"], "http")
        self.assertEqual(annotations[constants.ANNOTATION_HM_ID], "hm-1111")
        self.assertEqual(second_call[1]["resource_version"], "2")
        self.assertIs(second_call[1]["current"], latest_vip)

    def test_health_monitor_update_skips_conflict_retry_when_pool_changed(self):
        stale_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
            resource_version="1",
        )
        latest_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.2.2", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-2222"},
            resource_version="2",
        )
        self.mock_k8s.find_by_pool.return_value = stale_vip
        self.mock_k8s.get_virtualip.return_value = latest_vip
        self.mock_k8s.update_virtualip.side_effect = [
            k8s_client.exceptions.ApiException(
                status=409, reason="Conflict"
            ),
        ]

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "http_method": "GET",
            "url_path": "/healthz",
            "expected_codes": "200",
        })
        self.driver.health_monitor_update(FakeObj({}), hm)

        self.assertEqual(self.mock_k8s.update_virtualip.call_count, 1)

    def test_health_monitor_update_without_associated_virtualip_raises(self):
        self.mock_k8s.find_by_pool.return_value = None
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "loadbalancer_id": "lb-1111",
            "listener_id": "listener-1111",
        })

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "url_path": "/healthz",
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.health_monitor_update(FakeObj({}), hm)

        self.mock_k8s.update_virtualip.assert_not_called()
        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["loadbalancers"], [{
            "id": "lb-1111",
            "provisioning_status": "ACTIVE",
        }])
        self.assertEqual(status["listeners"], [{
            "id": "listener-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["pools"], [{
            "id": "pool-1111",
            "provisioning_status": "ERROR",
        }])
        self.assertEqual(status["healthmonitors"], [{
            "id": "hm-1111",
            "provisioning_status": "ERROR",
        }])

    def test_health_monitor_create_uses_member_protocol_port(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "protocol_port": 8080,
            }],
        })

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "http_method": "GET",
            "url_path": "/healthz",
            "expected_codes": "200",
        })
        self.driver.health_monitor_create(hm)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["healthCheck"]["http"]["port"], 8080)

    def test_health_monitor_create_prefers_member_monitor_port(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [{
                "member_id": "member-1111",
                "address": "10.0.1.1",
                "monitor_port": 9090,
                "protocol_port": 8080,
            }],
        })

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "TCP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
        })
        self.driver.health_monitor_create(hm)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["healthCheck"]["tcp"]["port"], 9090)

    def test_health_monitor_create_tls_hello(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 443, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "TLS-HELLO",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
        })
        self.driver.health_monitor_create(hm)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["healthCheck"]["type"], "tls-hello")
        self.assertEqual(spec["healthCheck"]["tcp"]["port"], 443)

    def test_health_monitor_create_rejects_udp_connect(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 53, "protocol": "UDP",
             "backends": [{"address": "10.0.1.1", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "UDP-CONNECT",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.health_monitor_create(hm)
        self.mock_k8s.update_virtualip.assert_not_called()

    def test_health_monitor_create_rejects_mixed_member_ports(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.1", "weight": 100},
                          {"address": "10.0.1.2", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [
                {"member_id": "member-1111", "protocol_port": 8080},
                {"member_id": "member-2222", "protocol_port": 8081},
            ],
        })

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "TCP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
        })

        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.health_monitor_create(hm)
        self.mock_k8s.update_virtualip.assert_not_called()

    def test_health_monitor_create_ignores_draining_member_ports(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.2", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [
                {
                    "member_id": "member-1111",
                    "address": "10.0.1.1",
                    "protocol_port": 8080,
                    "weight": 0,
                },
                {
                    "member_id": "member-2222",
                    "address": "10.0.1.2",
                    "protocol_port": 80,
                    "weight": 100,
                },
            ],
        })

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "url_path": "/healthz",
        })
        self.driver.health_monitor_create(hm)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["healthCheck"]["http"]["port"], 80)

    def test_health_monitor_create_ignores_disabled_member_ports(self):
        existing_vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP",
             "backends": [{"address": "10.0.1.2", "weight": 100}]},
            annotations={constants.ANNOTATION_POOL_ID: "pool-1111"},
        )
        self.mock_k8s.find_by_pool.return_value = existing_vip
        self.mock_driver_lib.get_pool.return_value = FakeObj({
            "pool_id": "pool-1111",
            "members": [
                {
                    "member_id": "member-1111",
                    "address": "10.0.1.1",
                    "protocol_port": 8080,
                    "weight": 100,
                    "admin_state_up": False,
                },
                {
                    "member_id": "member-2222",
                    "address": "10.0.1.2",
                    "protocol_port": 80,
                    "weight": 100,
                },
            ],
        })

        hm = FakeObj({
            "healthmonitor_id": "hm-1111",
            "pool_id": "pool-1111",
            "type": "HTTP",
            "delay": 10,
            "timeout": 5,
            "max_retries": 3,
            "max_retries_down": 2,
            "url_path": "/healthz",
        })
        self.driver.health_monitor_create(hm)

        spec = self.mock_k8s.update_virtualip.call_args[0][1]
        self.assertEqual(spec["healthCheck"]["http"]["port"], 80)

    def test_l7policy_not_supported(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.l7policy_create(FakeObj({}))

    def test_validate_flavor_valid(self):
        # Should not raise.
        self.driver.validate_flavor({"encap_type": "L3DSR", "dscp": "10"})

    def test_validate_flavor_invalid_encap(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.validate_flavor({"encap_type": "INVALID"})

    def test_validate_flavor_invalid_dscp(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.validate_flavor({"dscp": "999"})

    def test_validate_flavor_rejects_zero_dscp(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.validate_flavor({"encap_type": "L3DSR", "dscp": "0"})

    def test_validate_flavor_rejects_unknown_metadata(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.validate_flavor({
                "encap_type": "L3DSR",
                "encapType": "GRE4",
            })

    def test_validate_availability_zone_rejects_metadata(self):
        from octavia_lib.api.drivers import exceptions as driver_exc
        with self.assertRaises(driver_exc.UnsupportedOptionError):
            self.driver.validate_availability_zone({"encap_type": "L3DSR"})

    def test_virtualip_status_change_updates_octavia_status(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_HM_ID: "hm-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                    "member-2222": "10.0.1.2",
                }),
            },
            status={
                "healthyBackends": 2,
                "totalBackends": 2,
                "backends": [
                    {"address": "10.0.1.1", "healthy": True},
                    {"address": "10.0.1.2", "healthy": True},
                ],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                ],
            },
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        self.mock_driver_lib.update_loadbalancer_status.assert_called_once_with({
            "loadbalancers": [{
                "id": "lb-1111",
                "provisioning_status": "ACTIVE",
                "operating_status": "ONLINE",
            }],
            "listeners": [{
                "id": "listener-1111",
                "provisioning_status": "ACTIVE",
                "operating_status": "ONLINE",
            }],
            "pools": [{
                "id": "pool-1111",
                "provisioning_status": "ACTIVE",
                "operating_status": "ONLINE",
            }],
            "members": [
                {
                    "id": "member-1111",
                    "provisioning_status": "ACTIVE",
                    "operating_status": "ONLINE",
                },
                {
                    "id": "member-2222",
                    "provisioning_status": "ACTIVE",
                    "operating_status": "ONLINE",
                },
            ],
            "healthmonitors": [{
                "id": "hm-1111",
                "provisioning_status": "ACTIVE",
            }],
            "l7policies": [],
            "l7rules": [],
        })

    def test_virtualip_status_change_aggregates_loadbalancer_status(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
            },
            status={
                "healthyBackends": 1,
                "totalBackends": 1,
                "backends": [
                    {"address": "10.0.1.1", "healthy": True},
                ],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                ],
            },
        )
        other_vip = _make_vip(
            "octavia-bbbbbbbb-cccccccc",
            {"address": "203.0.113.10", "port": 443, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-2222",
            },
            status={
                "healthyBackends": 0,
                "totalBackends": 0,
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "False",
                        "reason": "NoBackends",
                    },
                ],
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [other_vip]

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["provisioning_status"], "ACTIVE"
        )
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "DEGRADED"
        )
        self.assertEqual(
            status["listeners"][0]["operating_status"], "ONLINE"
        )

    def test_virtualip_status_change_reports_draining_member(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                    "member-2222": "10.0.1.2",
                }),
                constants.ANNOTATION_DRAINING_MEMBER_IDS: json.dumps([
                    "member-1111",
                ]),
            },
            status={
                "healthyBackends": 1,
                "totalBackends": 1,
                "backends": [
                    {"address": "10.0.1.2", "healthy": True},
                ],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                ],
            },
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(status["members"], [
            {
                "id": "member-1111",
                "provisioning_status": "ACTIVE",
                "operating_status": "DRAINING",
            },
            {
                "id": "member-2222",
                "provisioning_status": "ACTIVE",
                "operating_status": "ONLINE",
            },
        ])

    def test_virtualip_status_change_reports_degraded(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                    "member-2222": "10.0.1.2",
                }),
            },
            status={
                "healthyBackends": 1,
                "totalBackends": 2,
                "backends": [
                    {"address": "10.0.1.1", "healthy": True},
                    {"address": "10.0.1.2", "healthy": False},
                ],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                ],
            },
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["provisioning_status"], "ACTIVE"
        )
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "DEGRADED"
        )
        self.assertEqual(status["members"], [
            {
                "id": "member-1111",
                "provisioning_status": "ACTIVE",
                "operating_status": "ONLINE",
            },
            {
                "id": "member-2222",
                "provisioning_status": "ACTIVE",
                "operating_status": "OFFLINE",
            },
        ])

    def test_virtualip_status_change_reports_error_when_route_failed(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                    "member-2222": "10.0.1.2",
                }),
            },
            status={
                "healthyBackends": 2,
                "totalBackends": 2,
                "backends": [
                    {"address": "10.0.1.1", "healthy": True},
                    {"address": "10.0.1.2", "healthy": True},
                ],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                    {
                        "type": "RouteAdvertised",
                        "status": "Unknown",
                        "reason": "RouteUpdateFailed",
                    },
                ],
            },
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["provisioning_status"], "ACTIVE"
        )
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "ERROR"
        )
        self.assertEqual(
            status["listeners"][0]["operating_status"], "ERROR"
        )
        self.assertEqual(
            status["pools"][0]["operating_status"], "ERROR"
        )

    def test_virtualip_status_change_reports_degraded_for_retained_old_vip(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
                constants.ANNOTATION_MEMBER_MAP: json.dumps({
                    "member-1111": "10.0.1.1",
                    "member-2222": "10.0.1.2",
                }),
            },
            status={
                "healthyBackends": 2,
                "totalBackends": 2,
                "backends": [
                    {"address": "10.0.1.1", "healthy": True},
                    {"address": "10.0.1.2", "healthy": True},
                ],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                    {
                        "type": "Serving",
                        "status": "Unknown",
                        "reason": "RetainedOldVIP",
                    },
                    {
                        "type": "RouteAdvertised",
                        "status": "True",
                        "reason": "Advertised",
                    },
                    {
                        "type": "DataPlaneReady",
                        "status": "False",
                        "reason": "RetainedOldVIP",
                    },
                ],
            },
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["provisioning_status"], "ACTIVE"
        )
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "DEGRADED"
        )
        self.assertEqual(
            status["listeners"][0]["operating_status"], "DEGRADED"
        )
        self.assertEqual(
            status["pools"][0]["operating_status"], "DEGRADED"
        )

    def test_virtualip_status_change_reports_degraded_when_agent_status_expired(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
            status={
                "healthyBackends": 0,
                "totalBackends": 2,
                "conditions": [
                    {"type": "Ready", "status": "True"},
                    {
                        "type": "Serving",
                        "status": "Unknown",
                        "reason": "AgentStatusExpired",
                    },
                    {
                        "type": "RouteAdvertised",
                        "status": "Unknown",
                        "reason": "AgentStatusExpired",
                    },
                ],
            },
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "DEGRADED"
        )
        self.assertEqual(
            status["listeners"][0]["operating_status"], "DEGRADED"
        )
        self.assertEqual(
            status["pools"][0]["operating_status"], "DEGRADED"
        )

    def test_virtualip_status_change_uses_degraded_for_expired_listener_aggregate(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
            },
            status={
                "healthyBackends": 1,
                "totalBackends": 1,
                "backends": [
                    {"address": "10.0.1.1", "healthy": True},
                ],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                ],
            },
        )
        unknown_vip = _make_vip(
            "octavia-bbbbbbbb-cccccccc",
            {"address": "203.0.113.10", "port": 443, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-2222",
            },
            status={
                "healthyBackends": 0,
                "totalBackends": 2,
                "conditions": [
                    {"type": "Ready", "status": "True"},
                    {
                        "type": "Serving",
                        "status": "Unknown",
                        "reason": "AgentStatusExpired",
                    },
                    {
                        "type": "RouteAdvertised",
                        "status": "Unknown",
                        "reason": "AgentStatusExpired",
                    },
                ],
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [unknown_vip]

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "DEGRADED"
        )
        self.assertEqual(
            status["listeners"][0]["operating_status"], "ONLINE"
        )

    def test_virtualip_status_change_reports_error_when_not_ready(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
            },
            status={
                "healthyBackends": 0,
                "totalBackends": 2,
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "False",
                        "reason": "InvalidSpec",
                    },
                ],
            },
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["provisioning_status"], "ERROR"
        )
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "ERROR"
        )

    def test_ready_false_status_ignores_stale_agent_conditions(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
                constants.ANNOTATION_POOL_ID: "pool-1111",
            },
            status={
                "observedGeneration": 1,
                "healthyBackends": 1,
                "totalBackends": 1,
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "False",
                        "reason": "InvalidSpec",
                        "observedGeneration": 2,
                    },
                    {
                        "type": "Serving",
                        "status": "True",
                        "observedGeneration": 1,
                    },
                    {
                        "type": "RouteAdvertised",
                        "status": "True",
                        "observedGeneration": 1,
                    },
                ],
            },
            generation=2,
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["provisioning_status"], "ERROR"
        )
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "ERROR"
        )
        self.assertEqual(
            status["listeners"][0]["operating_status"], "ERROR"
        )
        self.assertEqual(
            status["pools"][0]["operating_status"], "ERROR"
        )

    def test_virtualip_status_change_reports_offline_without_backends(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
                constants.ANNOTATION_LISTENER_ID: "listener-1111",
            },
            status={
                "healthyBackends": 0,
                "totalBackends": 0,
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "False",
                        "reason": "NoBackends",
                    },
                ],
            },
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        status = self.mock_driver_lib.update_loadbalancer_status.call_args[0][0]
        self.assertEqual(
            status["loadbalancers"][0]["provisioning_status"], "ACTIVE"
        )
        self.assertEqual(
            status["loadbalancers"][0]["operating_status"], "OFFLINE"
        )

    def test_virtualip_status_change_waits_for_ready_condition(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
            },
            status={},
        )

        self.driver._on_virtualip_status_change("ADDED", vip)

        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_virtualip_status_change_skips_stale_status_generation(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
            },
            status={
                "observedGeneration": 1,
                "healthyBackends": 1,
                "totalBackends": 1,
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "True",
                    },
                ],
            },
            generation=2,
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_virtualip_status_change_skips_stale_ready_condition(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
            },
            status={
                "healthyBackends": 1,
                "totalBackends": 1,
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "True",
                        "observedGeneration": 1,
                    },
                ],
            },
            generation=2,
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_virtualip_status_change_skips_stale_route_condition(self):
        vip = _make_vip(
            "octavia-bbbbbbbb-aaaaaaaa",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={
                constants.ANNOTATION_LB_ID: "lb-1111",
            },
            status={
                "healthyBackends": 1,
                "totalBackends": 1,
                "conditions": [
                    {
                        "type": "Ready",
                        "status": "True",
                        "observedGeneration": 2,
                    },
                    {
                        "type": "RouteAdvertised",
                        "status": "True",
                        "observedGeneration": 1,
                    },
                ],
            },
            generation=2,
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()

    def test_virtualip_status_change_ignores_unmanaged_vip(self):
        vip = _make_vip(
            "manual-vip",
            {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
            annotations={},
        )

        self.driver._on_virtualip_status_change("MODIFIED", vip)

        self.mock_driver_lib.update_loadbalancer_status.assert_not_called()


if __name__ == "__main__":
    unittest.main()
