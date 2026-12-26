# Copyright 2025 ArcaLB Authors
# SPDX-License-Identifier: Apache-2.0

"""Tempest smoke tests for the arca Octavia provider driver.

Run in an OpenStack Tempest environment with octavia-tempest-plugin installed.
See README.md in this directory.
"""

from octavia_tempest_plugins.octavia_tempest_plugin import base as lb_base
from tempest.lib import decorators


class ArcaProviderSmokeTest(lb_base.LoadBalancerTestBase):
    """Basic lifecycle and status mapping checks for the arca provider."""

    @decorators.idempotent_id("6c6a2f5e-2a9a-4d8e-9f6e-arca00000001")
    def test_arca_loadbalancer_listener_pool_member_lifecycle(self):
        lb = self.lb_client.create_loadbalancer(
            name="arca-tempest-lb",
            provider="arca",
        )
        lb_id = lb["loadbalancer"]["id"]
        self.addCleanup(
            self.lb_client.delete_loadbalancer, lb_id, cascade=True
        )

        listener = self.lb_client.create_listener(
            loadbalancer_id=lb_id,
            protocol="TCP",
            protocol_port=80,
        )
        listener_id = listener["listener"]["id"]

        pool = self.lb_client.create_pool(
            loadbalancer_id=lb_id,
            listener_id=listener_id,
            protocol="TCP",
            lb_algorithm="ROUND_ROBIN",
        )
        pool_id = pool["pool"]["id"]

        member = self.lb_client.create_member(
            pool_id=pool_id,
            address="10.0.1.10",
            protocol_port=80,
            weight=1,
        )
        self.addCleanup(
            self.lb_client.delete_member, pool_id, member["member"]["id"]
        )

        # Repeating an update with the same payload must be idempotent.
        self.lb_client.update_member(
            pool_id, member["member"]["id"], weight=1
        )

        show = self.lb_client.show_loadbalancer(lb_id)["loadbalancer"]
        self.assertIn(show["provisioning_status"], ("ACTIVE", "PENDING_UPDATE"))
        self.assertIn(show["operating_status"], ("ONLINE", "OFFLINE"))
