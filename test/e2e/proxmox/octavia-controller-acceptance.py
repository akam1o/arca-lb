#!/usr/bin/env python3
# Copyright 2025 ArcaLB Authors
# SPDX-License-Identifier: Apache-2.0
"""Exercise the Octavia provider driver directly against a real Controller.

This script runs without Kubernetes. It drives the same ArcaLBDriver methods
Octavia calls (listener/pool/member/health-monitor operations) against the
Controller REST API over mTLS, and verifies idempotent retries and status
synchronization.
"""

import argparse
import json
import logging
import sys
import threading
import time

from oslo_config import cfg

from octavia_arca_driver import constants
from octavia_arca_driver import driver as driver_module
from octavia_arca_driver.driver import ArcaLBDriver


class FakeObj:
    def __init__(self, data):
        self._data = data

    def to_dict(self, *_args, **_kwargs):
        return dict(self._data)


class FakeDriverLibrary:
    def __init__(self):
        self.loadbalancers = {}
        self.pools = {}
        self.members = {}
        self.healthmonitors = {}
        self.status_updates = []
        self.lock = threading.Lock()

    def get_loadbalancer(self, lb_id):
        return self.loadbalancers.get(lb_id)

    def get_pool(self, pool_id):
        return self.pools.get(pool_id)

    def get_member(self, member_id):
        return self.members.get(member_id)

    def get_healthmonitor(self, hm_id):
        return self.healthmonitors.get(hm_id)

    def update_loadbalancer_status(self, status_update):
        with self.lock:
            self.status_updates.append(status_update)
        return None


def parse_args():
    parser = argparse.ArgumentParser()
    parser.add_argument("--endpoint", required=True)
    parser.add_argument("--ca", required=True)
    parser.add_argument("--cert", required=True)
    parser.add_argument("--key", required=True)
    parser.add_argument("--namespace", default="default")
    parser.add_argument("--cluster-ref", default="vm-edge")
    parser.add_argument("--lb-id", required=True)
    parser.add_argument("--listener-id", required=True)
    parser.add_argument("--pool-id", required=True)
    parser.add_argument("--hm-id", required=True)
    parser.add_argument("--vip-address", required=True)
    parser.add_argument("--member1-id", required=True)
    parser.add_argument("--member1-address", required=True)
    parser.add_argument("--member2-id", required=True)
    parser.add_argument("--member2-address", required=True)
    parser.add_argument(
        "--action",
        required=True,
        choices=[
            "create",
            "retry-create",
            "update-weight",
            "remove-member",
            "restore-member",
            "update-hm",
            "delete",
        ],
    )
    return parser.parse_args()


def member_data(args, index, weight=1):
    if index == 1:
        member_id, address = args.member1_id, args.member1_address
    else:
        member_id, address = args.member2_id, args.member2_address
    return {
        "member_id": member_id,
        "id": member_id,
        "pool_id": args.pool_id,
        "address": address,
        "protocol_port": 80,
        "monitor_port": None,
        "weight": weight,
        "admin_state_up": True,
        "backup": False,
    }


def health_monitor_data(args, delay=2):
    return {
        "healthmonitor_id": args.hm_id,
        "pool_id": args.pool_id,
        "type": "HTTP",
        "delay": delay,
        "timeout": 1,
        "max_retries": 1,
        "max_retries_down": 2,
        "http_method": "GET",
        "url_path": "/healthz",
        "expected_codes": "200",
    }


def pool_data(args, members):
    return {
        "pool_id": args.pool_id,
        "listener_id": args.listener_id,
        "loadbalancer_id": args.lb_id,
        "protocol": "TCP",
        "lb_algorithm": "SOURCE_IP",
        "members": members,
    }


def listener_data(args, include_pool=False):
    listener = {
        "listener_id": args.listener_id,
        "loadbalancer_id": args.lb_id,
        "protocol": "TCP",
        "protocol_port": 80,
        "admin_state_up": True,
        "project_id": "project-1",
        "vip_address": args.vip_address,
    }
    if include_pool:
        listener["default_pool_id"] = args.pool_id
    return listener


def loadbalancer_data(args):
    return {
        "loadbalancer_id": args.lb_id,
        "vip_address": args.vip_address,
        "admin_state_up": True,
        "flavor": {},
    }


def build_driver(args, fake):
    conf = cfg.ConfigOpts()
    constants.register_opts(conf)
    overrides = {
        "connection_mode": "controller",
        "controller_endpoint": args.endpoint,
        "controller_ca_file": args.ca,
        "controller_cert_file": args.cert,
        "controller_key_file": args.key,
        "controller_timeout": 10.0,
        "namespace": args.namespace,
        "default_encap_type": "GRE4",
        "default_cluster_ref": args.cluster_ref,
        "status_sync_interval": 1,
    }
    for key, value in overrides.items():
        conf.set_override(key, value, group="driver_arca")

    original_library = driver_module.driver_lib.DriverLibrary
    original_conf = driver_module.CONF
    driver_module.driver_lib.DriverLibrary = lambda: fake
    driver_module.CONF = conf
    try:
        driver = ArcaLBDriver()
    finally:
        driver_module.driver_lib.DriverLibrary = original_library
        driver_module.CONF = original_conf
    return driver


def vip_name_for(args):
    # Match the driver's deterministic naming without constructing a driver.
    from octavia_arca_driver.controller_client import ControllerVirtualIPClient

    client = ControllerVirtualIPClient.__new__(ControllerVirtualIPClient)
    return client._resource_name(args.lb_id, args.listener_id)


def wait_vip_ready(driver, name, timeout=45):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        last = driver._k8s.get_virtualip(name)
        status = (last or {}).get("status") or {}
        agents = status.get("agents") or []
        if status.get("ready") and len(agents) == 2 and all(
            agent.get("fresh") for agent in agents
        ):
            return last
        time.sleep(0.5)
    raise RuntimeError(
        f"VirtualIP {name} did not become ready in {timeout}s: {last}"
    )


def wait_octavia_online(fake, lb_id, timeout=20):
    deadline = time.time() + timeout
    while time.time() < deadline:
        with fake.lock:
            updates = list(fake.status_updates)
        for update in reversed(updates):
            for entry in update.get("loadbalancers", []):
                if (
                    entry.get("id") == lb_id
                    and entry.get("provisioning_status") == "ACTIVE"
                    and entry.get("operating_status") == "ONLINE"
                ):
                    return update
        time.sleep(0.5)
    raise RuntimeError(
        f"Octavia status watcher did not report ONLINE for {lb_id}"
    )


def assert_vip_shape(vip, args, backends, health_interval=None):
    if not vip:
        raise RuntimeError("VirtualIP was not created")
    metadata = vip.get("metadata") or {}
    if metadata.get("annotations", {}).get(constants.ANNOTATION_LISTENER_ID) != args.listener_id:
        raise RuntimeError(f"listener annotation missing: {metadata}")
    if vip.get("owner") != "rest:octavia-driver":
        raise RuntimeError(f"unexpected owner: {vip.get('owner')}")
    spec = vip.get("spec") or {}
    if spec.get("clusterRef") != args.cluster_ref:
        raise RuntimeError(f"unexpected clusterRef: {spec}")
    if spec.get("address") != args.vip_address or spec.get("port") != 80:
        raise RuntimeError(f"unexpected VIP spec: {spec}")
    if len(spec.get("backends") or []) != backends:
        raise RuntimeError(f"unexpected backends: {spec.get('backends')}")
    if health_interval is not None:
        hc = spec.get("healthCheck") or {}
        if hc.get("intervalSeconds") != health_interval:
            raise RuntimeError(f"unexpected healthCheck: {hc}")


def main():
    logging.basicConfig(level=logging.WARNING)
    args = parse_args()
    fake = FakeDriverLibrary()
    m1 = member_data(args, 1)
    m2 = member_data(args, 2)
    hm = health_monitor_data(args)
    fake.loadbalancers[args.lb_id] = loadbalancer_data(args)
    fake.healthmonitors[args.hm_id] = hm
    fake.members[args.member1_id] = m1
    fake.members[args.member2_id] = m2

    if args.action == "remove-member":
        fake.pools[args.pool_id] = pool_data(args, [m1])
    else:
        fake.pools[args.pool_id] = pool_data(args, [m1, m2])

    driver = build_driver(args, fake)
    name = vip_name_for(args)

    if args.action == "create":
        driver.loadbalancer_create(FakeObj(loadbalancer_data(args)))
        driver.listener_create(FakeObj(listener_data(args)))
        driver.pool_create(FakeObj(pool_data(args, [m1, m2])))
        driver.member_create(FakeObj(m1))
        driver.member_create(FakeObj(m2))
        driver.health_monitor_create(FakeObj(hm))
        vip = wait_vip_ready(driver, name)
        assert_vip_shape(vip, args, 2, health_interval=2)
        wait_octavia_online(fake, args.lb_id)
    elif args.action == "retry-create":
        driver.listener_create(FakeObj(listener_data(args, include_pool=True)))
        vip = wait_vip_ready(driver, name)
        assert_vip_shape(vip, args, 2, health_interval=2)
        existing = driver._k8s.find_by_listener(args.listener_id)
        matches = [
            item for item in driver._k8s.find_by_loadbalancer(args.lb_id)
            if (item.get("metadata") or {}).get("name") == name
        ]
        if not existing or len(matches) != 1:
            raise RuntimeError(
                f"retry duplicated VirtualIP: existing={existing} matches={matches}"
            )
    elif args.action == "update-weight":
        updated_m2 = dict(m2, weight=5)
        fake.members[args.member2_id] = updated_m2
        fake.pools[args.pool_id]["members"] = [m1, updated_m2]
        driver.member_update(FakeObj(m2), FakeObj(updated_m2))
        vip = wait_vip_ready(driver, name)
        assert_vip_shape(vip, args, 2, health_interval=2)
        weights = {
            b["address"]: b.get("weight")
            for b in vip["spec"]["backends"]
        }
        if weights.get(args.member2_address) != 5:
            raise RuntimeError(f"member weight update not persisted: {weights}")
    elif args.action == "remove-member":
        driver.member_delete(FakeObj(m2))
        vip = wait_vip_ready(driver, name)
        assert_vip_shape(vip, args, 1, health_interval=2)
        if vip["spec"]["backends"][0]["address"] != args.member1_address:
            raise RuntimeError(f"wrong remaining backend: {vip['spec']['backends']}")
    elif args.action == "restore-member":
        driver.member_create(FakeObj(m2))
        vip = wait_vip_ready(driver, name)
        assert_vip_shape(vip, args, 2, health_interval=2)
    elif args.action == "update-hm":
        updated_hm = health_monitor_data(args, delay=3)
        fake.healthmonitors[args.hm_id] = updated_hm
        driver.health_monitor_update(FakeObj(hm), FakeObj(updated_hm))
        vip = wait_vip_ready(driver, name)
        assert_vip_shape(vip, args, 2, health_interval=3)
    elif args.action == "delete":
        driver.loadbalancer_delete(
            FakeObj(loadbalancer_data(args)), cascade=True
        )
        deadline = time.time() + 15
        while time.time() < deadline:
            if driver._k8s.get_virtualip(name) is None:
                break
            time.sleep(0.5)
        else:
            raise RuntimeError(f"VirtualIP {name} still exists after delete")
        matches = driver._k8s.find_by_loadbalancer(args.lb_id)
        if matches:
            raise RuntimeError(f"VirtualIPs remain for loadbalancer: {matches}")

    print(json.dumps({"action": args.action, "vip": name, "ok": True}))


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:  # noqa: BLE001 - CLI should print failure reason
        print(f"error: {exc}", file=sys.stderr)
        raise
