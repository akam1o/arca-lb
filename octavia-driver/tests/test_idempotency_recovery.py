# Copyright 2025 ArcaLB Authors
# SPDX-License-Identifier: Apache-2.0

"""Idempotency and status divergence recovery tests for the Octavia driver."""

import json
import unittest
from unittest import mock

from kubernetes import client as k8s_client

from octavia_arca_driver import constants
from octavia_arca_driver.driver import ArcaLBDriver


class FakeObj:
    def __init__(self, data):
        self._data = data

    def to_dict(self):
        return self._data


def _vip(name, annotations, status, generation=1):
    vip = {
        "apiVersion": constants.VIRTUALIP_API_VERSION,
        "kind": constants.VIRTUALIP_KIND,
        "metadata": {
            "name": name,
            "namespace": "arca-lb-system",
            "generation": generation,
            "labels": {
                constants.LABEL_MANAGED_BY: constants.LABEL_MANAGED_BY_VALUE,
            },
            "annotations": dict(annotations),
        },
        "spec": {"address": "203.0.113.10", "port": 80, "protocol": "TCP"},
        "status": status,
    }
    if status and status.get("conditions"):
        status.setdefault("observedGeneration", generation)
        for condition in status["conditions"]:
            condition.setdefault("observedGeneration", generation)
    return vip


class TestIdempotencyAndRecovery(unittest.TestCase):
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

    def test_listener_create_retry_is_idempotent_on_conflict(self):
        lb_id = "bbbbbbbb-1111-2222-3333-444444444444"
        listener_id = "aaaaaaaa-1111-2222-3333-444444444444"
        listener = FakeObj({
            "listener_id": listener_id,
            "loadbalancer_id": lb_id,
            "protocol": "TCP",
            "protocol_port": 80,
            "vip_address": "203.0.113.10",
            "project_id": "test-project",
            "admin_state_up": True,
        })
        annotations = {
            constants.ANNOTATION_LB_ID: lb_id,
            constants.ANNOTATION_LISTENER_ID: listener_id,
            constants.ANNOTATION_PROJECT_ID: "test-project",
            constants.ANNOTATION_LISTENER_ADMIN_STATE_UP: "true",
        }
        existing = _vip(
            f"octavia-{lb_id[:8]}-{listener_id[:8]}", annotations, {}
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [existing]
        self.mock_k8s.create_virtualip.side_effect = (
            k8s_client.exceptions.ApiException(status=409, reason="Conflict")
        )
        self.mock_k8s.get_virtualip.return_value = existing
        self.mock_k8s.update_virtualip.return_value = existing

        self.driver.listener_create(listener)

        self.assertEqual(self.mock_k8s.create_virtualip.call_count, 1)
        self.assertEqual(self.mock_k8s.update_virtualip.call_count, 1)
        call = self.mock_k8s.update_virtualip.call_args
        self.assertEqual(
            call.args[0], f"octavia-{lb_id[:8]}-{listener_id[:8]}"
        )
        self.assertEqual(call.args[1]["address"], "203.0.113.10")
        self.assertEqual(call.args[1]["port"], 80)

    def test_status_divergence_recovers_after_virtualip_becomes_healthy(self):
        lb_id = "lb-1111"
        listener_id = "listener-1111"
        pool_id = "pool-1111"
        annotations = {
            constants.ANNOTATION_LB_ID: lb_id,
            constants.ANNOTATION_LISTENER_ID: listener_id,
            constants.ANNOTATION_POOL_ID: pool_id,
            constants.ANNOTATION_MEMBER_MAP: json.dumps({
                "member-1111": "10.0.1.1",
            }),
        }
        broken = _vip(
            "octavia-lb-1111-listener-1111",
            annotations,
            {
                "healthyBackends": 1,
                "totalBackends": 1,
                "backends": [{"address": "10.0.1.1", "healthy": True}],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                    {"type": "Serving", "status": "True"},
                    {"type": "RouteAdvertised", "status": "False"},
                ],
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [broken]
        self.driver._on_virtualip_status_change("MODIFIED", broken)
        broken_update = (
            self.mock_driver_lib.update_loadbalancer_status.call_args.args[0]
        )
        self.assertEqual(
            broken_update["loadbalancers"][0]["operating_status"], "ERROR"
        )

        recovered = _vip(
            "octavia-lb-1111-listener-1111",
            annotations,
            {
                "healthyBackends": 1,
                "totalBackends": 1,
                "backends": [{"address": "10.0.1.1", "healthy": True}],
                "conditions": [
                    {"type": "Ready", "status": "True"},
                    {"type": "Serving", "status": "True"},
                    {"type": "RouteAdvertised", "status": "True"},
                    {"type": "DataPlaneReady", "status": "True"},
                ],
            },
        )
        self.mock_k8s.find_by_loadbalancer.return_value = [recovered]
        self.driver._on_virtualip_status_change("MODIFIED", recovered)
        recovered_update = (
            self.mock_driver_lib.update_loadbalancer_status.call_args.args[0]
        )
        self.assertEqual(
            recovered_update["loadbalancers"][0]["operating_status"],
            "ONLINE",
        )
        self.assertEqual(
            recovered_update["listeners"][0]["operating_status"], "ONLINE"
        )
