# Copyright 2025 ArcaLB Authors
# SPDX-License-Identifier: Apache-2.0

"""HTTPS Controller REST client for the ArcaLB Octavia driver.

This client exposes the same VirtualIP-oriented surface as the Kubernetes
VirtualIPClient so the provider driver can run directly against the central
Controller without Kubernetes.
"""

import hashlib
import json
import logging
import ssl
import threading
import urllib.error
import urllib.parse
import urllib.request

from kubernetes import client as k8s_client

from octavia_arca_driver import constants

LOG = logging.getLogger(__name__)

DEFAULT_CALLBACK_RETRY_DELAYS = (0.25, 1.0, 2.0)


class ControllerVirtualIPClient:
    """Client for VirtualIP operations on the Controller REST API."""

    def __init__(self, endpoint, ca_file, cert_file, key_file,
                 namespace="default", timeout=10.0):
        if not endpoint:
            raise ValueError("controller_endpoint is required")
        if not ca_file or not cert_file or not key_file:
            raise ValueError(
                "controller_ca_file, controller_cert_file and "
                "controller_key_file are required"
            )
        self._endpoint = endpoint.rstrip("/")
        self._namespace = namespace or "default"
        self._timeout = float(timeout or 10.0)
        context = ssl.create_default_context(cafile=ca_file)
        context.load_cert_chain(certfile=cert_file, keyfile=key_file)
        self._opener = urllib.request.build_opener(
            urllib.request.HTTPSHandler(context=context)
        )

    @property
    def namespace(self):
        return self._namespace

    def _resource_name(self, lb_id, listener_id):
        raw_name = f"{lb_id}:{listener_id}".encode()
        return f"octavia-{hashlib.sha256(raw_name).hexdigest()[:40]}"

    def _vip_path(self, name):
        namespace = urllib.parse.quote(self._namespace, safe="")
        quoted_name = urllib.parse.quote(name, safe="")
        return f"/api/v1/vips/{namespace}/{quoted_name}"

    def _request(self, method, path, body=None, headers=None):
        data = None
        if body is not None:
            data = json.dumps(body).encode("utf-8")
        request_headers = {
            "Accept": "application/json",
            "Content-Type": "application/json",
        }
        if headers:
            request_headers.update(headers)
        request = urllib.request.Request(
            self._endpoint + path,
            data=data,
            headers=request_headers,
            method=method,
        )
        try:
            with self._opener.open(request, timeout=self._timeout) as response:
                raw = response.read()
                payload = json.loads(raw.decode("utf-8")) if raw else None
                return response.status, payload
        except urllib.error.HTTPError as exc:
            raw = exc.read().decode("utf-8", "replace")
            reason = raw
            try:
                parsed = json.loads(raw)
                if isinstance(parsed, dict) and parsed.get("error"):
                    reason = str(parsed["error"])
            except (ValueError, TypeError):
                pass
            raise k8s_client.exceptions.ApiException(
                status=exc.code, reason=reason
            ) from exc
        except urllib.error.URLError as exc:
            raise k8s_client.exceptions.ApiException(
                status=0, reason=str(exc.reason)
            ) from exc

    def create_virtualip(self, name, spec, annotations=None, labels=None):
        """Create a VirtualIP via POST /api/v1/vips."""
        del labels
        annotations = annotations or {}
        body = {
            "apiVersion": constants.VIRTUALIP_API_VERSION,
            "kind": constants.VIRTUALIP_KIND,
            "metadata": {
                "name": name,
                "namespace": self._namespace,
                "annotations": annotations,
            },
            "spec": spec,
        }
        digest = hashlib.sha256(
            json.dumps(
                {"spec": spec, "annotations": annotations},
                sort_keys=True,
                default=str,
            ).encode("utf-8")
        ).hexdigest()[:16]
        headers = {
            "Idempotency-Key": f"octavia-create-{name}-{digest}",
        }
        LOG.info("Creating VirtualIP %s/%s via Controller", self._namespace, name)
        _, payload = self._request(
            "POST", "/api/v1/vips", body=body, headers=headers
        )
        return payload

    def update_virtualip(self, name, spec, annotations=None, labels=None,
                         resource_version=None, current=None):
        """Update a VirtualIP via PUT /api/v1/vips/{namespace}/{name}."""
        del labels, current
        metadata = {
            "name": name,
            "namespace": self._namespace,
        }
        if annotations is not None:
            metadata["annotations"] = annotations
        if resource_version:
            metadata["resourceVersion"] = str(resource_version)
        body = {
            "apiVersion": constants.VIRTUALIP_API_VERSION,
            "kind": constants.VIRTUALIP_KIND,
            "metadata": metadata,
            "spec": spec,
        }
        LOG.info("Updating VirtualIP %s/%s via Controller", self._namespace, name)
        _, payload = self._request(
            "PUT", self._vip_path(name), body=body
        )
        return payload

    def delete_virtualip(self, name):
        """Delete a VirtualIP; a missing resource is treated as already gone."""
        LOG.info("Deleting VirtualIP %s/%s via Controller", self._namespace, name)
        try:
            self._request("DELETE", self._vip_path(name))
        except k8s_client.exceptions.ApiException as exc:
            if exc.status == 404:
                LOG.warning(
                    "VirtualIP %s/%s not found, skipping delete",
                    self._namespace, name,
                )
            else:
                raise

    def get_virtualip(self, name):
        """Get a VirtualIP, returning None when it does not exist."""
        try:
            _, payload = self._request("GET", self._vip_path(name))
            return payload
        except k8s_client.exceptions.ApiException as exc:
            if exc.status == 404:
                return None
            raise

    def list_virtualips(self, label_selector=""):
        """List all VirtualIPs visible to the authenticated REST identity."""
        del label_selector
        _, payload = self._request("GET", "/api/v1/vips")
        if not isinstance(payload, dict):
            return {"items": []}
        return {"items": payload.get("items", []) or []}

    def _find_by_annotation(self, key, value, first=False):
        matches = []
        result = self.list_virtualips()
        for item in result.get("items", []):
            annotations = item.get("metadata", {}).get("annotations", {}) or {}
            if annotations.get(key) == value:
                if first:
                    return item
                matches.append(item)
        return None if first else matches

    def find_by_loadbalancer(self, lb_id):
        return self._find_by_annotation(
            constants.ANNOTATION_LB_ID, lb_id, first=False
        )

    def find_by_listener(self, listener_id):
        return self._find_by_annotation(
            constants.ANNOTATION_LISTENER_ID, listener_id, first=True
        )

    def find_by_pool(self, pool_id):
        return self._find_by_annotation(
            constants.ANNOTATION_POOL_ID, pool_id, first=True
        )


class ControllerVirtualIPStatusWatcher:
    """Polls Controller REST VIP status and invokes the driver callback."""

    def __init__(self, endpoint, ca_file, cert_file, key_file,
                 namespace="default", sync_interval=0, timeout=10.0):
        self._namespace = namespace
        self._sync_interval = max(int(sync_interval or 0), 1)
        self._client = ControllerVirtualIPClient(
            endpoint=endpoint,
            ca_file=ca_file,
            cert_file=cert_file,
            key_file=key_file,
            namespace=namespace,
            timeout=timeout,
        )
        self._stop_event = threading.Event()
        self._thread = None
        self._callback_retry_delays = DEFAULT_CALLBACK_RETRY_DELAYS
        self._callback_failures_total = 0
        self._callback_failure_streak = 0

    @property
    def callback_failures_total(self):
        return getattr(self, "_callback_failures_total", 0)

    @property
    def callback_failure_streak(self):
        return getattr(self, "_callback_failure_streak", 0)

    def health(self):
        return {
            "healthy": self.callback_failure_streak == 0,
            "running": (
                self._thread is not None and self._thread.is_alive()
            ),
            "callback_failures_total": self.callback_failures_total,
            "callback_failure_streak": self.callback_failure_streak,
        }

    def start(self, callback):
        self._stop_event.clear()
        self._thread = threading.Thread(
            target=self._poll_loop,
            args=(callback,),
            daemon=True,
            name="controller-vip-status-watcher",
        )
        self._thread.start()
        LOG.info("Controller VirtualIP status watcher started")

    def stop(self):
        self._stop_event.set()
        if self._thread:
            self._thread.join(timeout=5)
            if self._thread.is_alive():
                LOG.warning(
                    "Controller VirtualIP status watcher did not stop within timeout"
                )
            else:
                self._thread = None
        LOG.info("Controller VirtualIP status watcher stopped")

    def _poll_loop(self, callback):
        while not self._stop_event.is_set():
            try:
                result = self._client.list_virtualips()
                for obj in result.get("items", []):
                    if self._stop_event.is_set():
                        break
                    self._invoke_callback(callback, "SYNC", obj)
            except Exception:
                if not self._stop_event.is_set():
                    LOG.exception(
                        "Controller VirtualIP status poll error; retrying"
                    )
            self._stop_event.wait(timeout=self._sync_interval)

    def _invoke_callback(self, callback, event_type, obj):
        name = obj.get("metadata", {}).get("name", "unknown")
        delays = getattr(
            self, "_callback_retry_delays", DEFAULT_CALLBACK_RETRY_DELAYS
        )
        for attempt in range(len(delays) + 1):
            try:
                callback(event_type, obj)
                self._callback_failure_streak = 0
                return True
            except Exception:
                self._callback_failures_total = (
                    getattr(self, "_callback_failures_total", 0) + 1
                )
                self._callback_failure_streak = (
                    getattr(self, "_callback_failure_streak", 0) + 1
                )
                if attempt >= len(delays) or self._stop_event.is_set():
                    LOG.exception(
                        "Controller status callback for %s failed after "
                        "%d/%d attempts; failures_total=%d "
                        "failure_streak=%d",
                        name,
                        attempt + 1,
                        len(delays) + 1,
                        self._callback_failures_total,
                        self._callback_failure_streak,
                    )
                    return False
                if self._stop_event.wait(timeout=delays[attempt]):
                    return False
        return False
