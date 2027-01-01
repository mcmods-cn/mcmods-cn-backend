"""Disposable kind reference lab. Run with Python 3.10+, Git, Docker, kind, kubectl, OpenSSL."""

import argparse
import base64
import hashlib
import sys
import http.client
import json
import os
import re
import secrets
import socket
import ssl
import subprocess
import tempfile
import time
import xml.etree.ElementTree as ET
from pathlib import Path

NS = "mcmods-lab"
STATE = Path.home() / ".mcmods-audit-kind"
KCFG = STATE / "kubeconfig"
OWNER = STATE / "kube-system.uid"
INTENT = STATE / "creation.json"
NAME = "mcmods-audit"
CTX = "kind-" + NAME


def select_cluster(name):
    global NAME, CTX
    if not re.fullmatch("mcmods-audit-[a-f0-9]{16}", name):
        raise RuntimeError("Invalid kind ownership token")
    NAME, CTX = name, "kind-" + name


def select_saved_cluster():
    select_cluster(json.loads(INTENT.read_text())["name"])

WEB = "57098a5ecceeacee8ffe62c0ae0ba3d718dec3c1"
# The default backend is the exact build context of this working tree.
ROOT = Path(__file__).resolve().parents[1]


sys.path.insert(0, str(ROOT / "deploy/release"))
from baseline import GENERATION


def backend_digest():
    h = hashlib.sha256()
    paths = [ROOT / f for f in ("go.mod", "go.sum", "main.go", "Dockerfile", ".dockerignore")]
    for folder in ("internal", "cmd/db-initialize", "cmd/stream-archive"):
        paths.extend(p for p in (ROOT / folder).rglob("*.go")
                     if not p.name.endswith("_test.go") and "testdata" not in p.parts)
    for path in sorted(paths):
        h.update(path.relative_to(ROOT).as_posix().encode() + b"\0")
        h.update(hashlib.sha256(path.read_bytes()).digest())
    return h.hexdigest()


API = backend_digest()
MINIO = "07c3a429bfed433e49018cb0f78a52145d4bedeb"
NODE = "kindest/node:v1.34.0@sha256:7416a61b42b1662ca6ca89f02028ac133a309a2a30ba309614e8ec94d976dc5a"
NGINX = "nginx:1.28.0-alpine@sha256:30f1c0d78e0ad60901648be663a710bdadf19e4c10ac6782c235200619158284"
PUBLIC = "https://mcmods.test:8443"
IMAGES = {
    "pg": "postgres@sha256:5a5a84b19854a9ffaa54082c166ff4ec27473a361e496e5ea167f298f2da9722",
    "redis": "redis@sha256:c6eabf748fc7a61dbb5a705c78bcf3d6377b1127a97d0ce965c11c44ba46896f",
    "nats": "nats@sha256:e4bf19f15fd3218814a4e3c9e0064e1334bd8aa20d5984b9f1a0afd084f8cc00",
    "typesense": "typesense/typesense@sha256:316b7e71c21f7e5e5caa8daa150e1b3f2be8c876081ee1f77bc2d92cd7f137d0",
    "minio": "mcmods-audit/minio:" + MINIO[:12],
}
PORTS = {
    "pg": 5432,
    "redis": 6379,
    "nats": 4222,
    "typesense": 8108,
    "minio": 9000,
    "api": 8080,
    "web": 3000,
    "gateway": 8443,
}
CONF = {
    "APP_ENV": "test",
    "APP_ADDR": ":8080",
    "APP_REPLICA_COUNT": "4",
    "APP_SHARED_MODE": "true",
    "DB_SCHEMA_MODE": "verify",
    "DB_PEAK_INSTANCES": "8",
    "METRICS_ADDR": ":9090",
    "LOG_FORMAT": "json",
    "REDIS_MODE": "standalone",
    "REDIS_DIAL_TIMEOUT_MS": "200",
    "REDIS_READ_TIMEOUT_MS": "200",
    "REDIS_WRITE_TIMEOUT_MS": "200",
    "NATS_JETSTREAM_REPLICAS": "1",
    "NATS_JETSTREAM_MAX_BYTES": "268435456",
    "NATS_JETSTREAM_MAX_AGE_SECONDS": "86400",
    "TMP_MAX_BYTES": "1610612736",
    "MCMODS_SKIP_DOTENV": "true",
    "DB_HOST": "pg",
    "DB_NAME": "mcmods",
    "DB_USER": "mcmods",
    "DB_SSLMODE": "disable",
    "DB_MAX_CONNS": "8",
    "DB_MIN_CONNS": "1",
    "ACTIVITY_DB_MAX_CONNS": "2",
    "ACTIVITY_DB_MIN_CONNS": "1",
    "FRONTEND_ORIGIN": PUBLIC,
    "REDIS_ENABLED": "true",
    "REDIS_REQUIRED": "true",
    "REDIS_RATE_LIMIT_FAIL_CLOSED": "true",
    "REDIS_AUTH_RATE_LIMIT_ENABLED": "true",
    "REDIS_ADDR": "redis:6379",
    "REDIS_NAMESPACE": "kind-lab",
    "NATS_URL": "nats://nats:4222",
    "NATS_ENABLED": "true",
    "NATS_JETSTREAM_ENABLED": "true",
    "NATS_SUBJECT_PREFIX": "mcmods_lab",
    "NATS_JETSTREAM_ACK_WAIT_SECONDS": "12",
    "TYPESENSE_ENABLED": "true",
    "TYPESENSE_URL": "http://typesense:8108",
    "YGGDRASIL_ENABLED": "false",
    "SMTP_ENABLED": "false",
}


def call(*args, data=None, capture=False, cwd=None):
    return subprocess.run(
        list(map(str, args)),
        input=data,
        capture_output=capture,
        cwd=cwd,
        text=True,
        encoding="utf-8",
        check=True,
    ).stdout


def kube_cmd(*args):
    return ["kubectl", "--kubeconfig", str(KCFG), "--context", CTX, "-n", NS, *args]


def k(*args, **kwargs):
    return call(*kube_cmd(*args), **kwargs)


def check_owner():
    uid = k("get", "namespace", "kube-system", "-o", "jsonpath={.metadata.uid}", capture=True)
    if not uid.strip() or not OWNER.exists() or OWNER.read_text().strip() != uid.strip():
        raise SystemExit("Lab cluster ownership differs from the saved kube-system UID.")


def obj(kind, name, spec=None, version="v1", **fields):
    result = {"apiVersion": version, "kind": kind, "metadata": {"name": name, "namespace": NS}, **fields}
    if spec is not None:
        result["spec"] = spec
    return result


def labels(name):
    return {"app": name, "zone": "lab-a"}


def svc(name):
    port = {"name": "main", "port": PORTS[name], "targetPort": PORTS[name]}
    spec = {"ports": [port], "selector": labels(name)}
    if name == "gateway":
        spec["type"] = "NodePort"
        port["nodePort"] = 30443
    return obj("Service", name, spec)


def secenv(key, dest=None):
    return {"name": dest or key, "valueFrom": {"secretKeyRef": {"name": "lab-credentials", "key": key}}}


def val(name, value):
    return {"name": name, "value": value}


def pod(container, **fields):
    return {
        "automountServiceAccountToken": False,
        "enableServiceLinks": False,
        "containers": [container],
        **fields,
    }


def template(name, ps):
    return {"metadata": {"labels": labels(name)}, "spec": ps}


def deploy(name, count, ps):
    return obj(
        "Deployment",
        name,
        {
            "replicas": count,
            "selector": {"matchLabels": labels(name)},
            "strategy": {"type": "RollingUpdate", "rollingUpdate": {"maxUnavailable": 0, "maxSurge": 1}},
            "template": template(name, ps),
        },
        "apps/v1",
    )


def probe(port, path=None, period=5):
    check = {"httpGet": {"path": path, "port": port}} if path else {"tcpSocket": {"port": port}}
    return {**check, "periodSeconds": period, "timeoutSeconds": 2, "failureThreshold": 3}


def deps():
    entries = [svc(name) for name in PORTS]
    entries.append(obj("ConfigMap", "app", data=CONF))
    for name, image in IMAGES.items():
        target = "/var/lib/postgresql" if name == "pg" else "/data"
        port = PORTS[name]
        c = {
            "name": name,
            "image": image,
            "imagePullPolicy": "IfNotPresent",
            "ports": [{"containerPort": port}],
            "readinessProbe": probe(port),
            "volumeMounts": [{"name": "data", "mountPath": target}],
        }
        if name == "pg":
            c["args"] = ["postgres", "-c", "max_locks_per_transaction=512"]
            c["env"] = [
                val("POSTGRES_DB", "mcmods"),
                val("POSTGRES_USER", "mcmods"),
                secenv("DB_PASSWORD", "POSTGRES_PASSWORD"),
            ]
            c["readinessProbe"] = {
                "exec": {"command": ["pg_isready", "-U", "mcmods", "-d", "mcmods"]},
                "periodSeconds": 3,
            }
        elif name == "redis":
            c.update(args=["redis-server", "/auth/redis.conf"], env=[secenv("REDIS_PASSWORD")])
        elif name == "nats":
            c["ports"].append({"containerPort": 8222})
            c.update(args=["-c", "/auth/nats.conf"])
        elif name == "typesense":
            c.update(
                args=[
                    "--thread-pool-size=2",
                    "--num-collections-parallel-load=2",
                    "--data-dir=/data",
                    "--listen-port=8108",
                ],
                env=[secenv("TYPESENSE_API_KEY")],
            )
            c["readinessProbe"] = probe(port, "/health")
        else:
            c.update(
                args=["server", "/data"],
                env=[val("MINIO_ROOT_USER", "labstore"), secenv("MINIO_ROOT_PASSWORD"),
                     val("MINIO_API_CORS_ALLOW_ORIGIN", "https://mcmods.test:8443")],
            )
            c["readinessProbe"] = probe(port, "/minio/health/ready")
        claim = {
            "metadata": {"name": "data"},
            "spec": {"accessModes": ["ReadWriteOnce"], "resources": {"requests": {"storage": "4Gi"}}},
        }
        spec = pod(c, securityContext={"fsGroup": 1000})
        if name in ("nats", "redis"):
            c["volumeMounts"].append({"name": "auth", "mountPath": "/auth", "readOnly": True})
            spec["volumes"] = [{"name": "auth", "secret": {"secretName": "lab-credentials",
                "defaultMode": 0o440, "items": [{"key": name + ".conf", "path": name + ".conf"}]}}]
        entries.append(
            obj(
                "StatefulSet",
                name,
                {
                    "serviceName": name,
                    "replicas": 1,
                    "selector": {"matchLabels": labels(name)},
                    "template": template(name, spec),
                    "volumeClaimTemplates": [claim],
                },
                "apps/v1",
            )
        )
    return entries


GATEWAY = """
pid /tmp/nginx.pid;
events {}
http {
  access_log off;
  client_body_temp_path /tmp/client; proxy_temp_path /tmp/proxy;
  fastcgi_temp_path /tmp/fastcgi; uwsgi_temp_path /tmp/uwsgi; scgi_temp_path /tmp/scgi;
  client_max_body_size 12m; client_body_timeout 30s;
  proxy_connect_timeout 2s; proxy_next_upstream off; proxy_http_version 1.1; proxy_set_header Connection "";
  proxy_set_header Host $http_host;
  proxy_set_header Ali-Real-Client-Ip ""; proxy_set_header Ali-Cdn-Real-Ip "";
  proxy_set_header True-Client-IP ""; proxy_set_header Forwarded "";
  proxy_set_header Ali-Ip-Country ""; proxy_set_header IP-Country-Code "";
  proxy_set_header CF-IPCountry ""; proxy_set_header Ali-Ip-City ""; proxy_set_header IP-City "";
  proxy_set_header X-Forwarded-For $remote_addr; proxy_set_header X-Forwarded-Proto https;
  ssl_certificate /tls/tls.crt; ssl_certificate_key /tls/tls.key;
  server {
    listen 8443 ssl; server_name mcmods.test;
    location ~ ^/(api/)?(live|ready|metrics)$ { return 404; }
    location = /api/v1/realtime/events {
      proxy_buffering off; proxy_cache off; gzip off; proxy_read_timeout 75s;
      proxy_pass http://api:8080; proxy_intercept_errors off; error_page 502 504 = @down;
    }
    location ~ ^/api/v1/mods/[^/]+/catalog-imports/uploads/content$ {
      client_max_body_size 128m; proxy_request_buffering off; proxy_next_upstream off; proxy_read_timeout 120s;
      proxy_pass http://api:8080;
    }
    location = /api/v1/blueprints/uploads/content {
      client_max_body_size 32m; proxy_request_buffering off; proxy_next_upstream off; proxy_read_timeout 120s;
      proxy_pass http://api:8080;
    }
    location ~ ^/(api/v1|api/yggdrasil)(/|$) {
      proxy_request_buffering on; proxy_next_upstream off; proxy_read_timeout 120s;
      proxy_pass http://api:8080; proxy_intercept_errors off; error_page 502 504 = @down;
    }
    location @down { default_type application/json; add_header Retry-After 5 always;
      add_header Cache-Control no-store always; return 503 '{"error":"backend temporarily unavailable"}'; }
    location = /api/site-logo { client_max_body_size 8m; proxy_pass http://web:3000; }
    location / { proxy_pass http://web:3000; error_page 502 504 = @down; }
  }
  server {
    listen 8443 ssl; server_name objects.mcmods.test;
    client_max_body_size 1g;
    location / { proxy_request_buffering off; proxy_buffering off; proxy_next_upstream off; proxy_pass http://minio:9000; }
  }
}
"""


def locked(uid):
    return {
        "runAsNonRoot": True,
        "runAsUser": uid,
        "runAsGroup": uid,
        "allowPrivilegeEscalation": False,
        "readOnlyRootFilesystem": True,
        "capabilities": {"drop": ["ALL"]},
        "seccompProfile": {"type": "RuntimeDefault"},
    }


def app_env():
    return [
        secenv(x)
        for x in (
            "DB_PASSWORD",
            "REDIS_PASSWORD",
            "NATS_PASSWORD",
            "TYPESENSE_API_KEY",
            "JWT_SECRET",
            "SETTINGS_ENCRYPTION_KEY",
            "ANTI_ABUSE_HMAC_SECRET",
            "ANTI_ABUSE_IP_HASH_SECRET",
        )
    ] + [val("NATS_USERNAME", "lab")]


def app_resources(web_sha, api_sha, vip, target):
    result = [obj("ConfigMap", "gateway-config", data={"nginx.conf": GATEWAY})]
    for name, sha, count, uid in [("worker", api_sha, 2, 65532), ("api", api_sha, 2, 65532), ("web", web_sha, 3, 1001)]:
        image = "api" if name == "worker" else name
        port = PORTS[image]
        c = {
            "name": name,
            "image": "mcmods-audit/" + image + ":" + sha[:12],
            "imagePullPolicy": "Never",
            "securityContext": locked(uid),
            "ports": [{"containerPort": port}],
            "resources": {
                "requests": {"cpu": "100m", "memory": "128Mi", "ephemeral-storage": "128Mi"},
                "limits": {"cpu": "2", "memory": "1Gi", "ephemeral-storage": "3Gi"},
            },
            "volumeMounts": [{"name": "tmp", "mountPath": "/tmp"}],
        }
        vols = [{"name": "tmp", "emptyDir": {"sizeLimit": "2Gi"}}]
        if image == "api":
            c["ports"].append({"containerPort": 9090, "name": "metrics"})
            c.update(
                envFrom=[{"configMapRef": {"name": "app"}}], env=app_env() + [val("TMPDIR", "/tmp"), val("APP_ROLE", name)]
            )
            live, ready = "/live", "/ready"
        else:
            c["env"] = [
                val("HOSTNAME", "0.0.0.0"),
                val("NEXT_PUBLIC_API_BASE_URL", PUBLIC),
                val("NEXT_PUBLIC_SITE_URL", PUBLIC),
                val("NODE_EXTRA_CA_CERTS", "/lab-ca/ca.crt"),
                val("INTERNAL_API_BASE_URL", "http://api:8080"),
            ]
            live, ready = ("/api/live", "/api/ready") if target else (None, None)
            vols.extend(
                [
                    {"name": "cache", "emptyDir": {"sizeLimit": "512Mi"}},
                    {"name": "ca", "configMap": {"name": "lab-ca"}},
                ]
            )
            c["volumeMounts"].extend(
                [
                    {"name": "cache", "mountPath": "/app/.next/cache"},
                    {"name": "ca", "mountPath": "/lab-ca", "readOnly": True},
                ]
            )
        c.update(
            livenessProbe=probe(port, live, 10),
            readinessProbe={**probe(port, ready, 3), "failureThreshold": 2},
            startupProbe={**probe(port, live, 3), "failureThreshold": 60},
        )
        ps = pod(
            c,
            volumes=vols,
            securityContext={"fsGroup": uid},
            terminationGracePeriodSeconds=75,
            topologySpreadConstraints=[
                {
                    "maxSkew": 1,
                    "topologyKey": "kubernetes.io/hostname",
                    "whenUnsatisfiable": "ScheduleAnyway",
                    "labelSelector": {"matchLabels": labels(name)},
                }
            ],
        )
        if name == "web":
            ps["hostAliases"] = [{"ip": vip, "hostnames": ["mcmods.test", "objects.mcmods.test"]}]
        elif name == "api":
            ps["containers"].append(
                {
                    "name": "readiness-switch",
                    "image": NGINX,
                    "command": [
                        "sh",
                        "-c",
                        'trap "exit 0" TERM INT; while :; do sleep 1 & wait $!; done',
                    ],
                    "securityContext": locked(101),
                    "volumeMounts": [{"name": "switch", "mountPath": "/tmp"}],
                    "readinessProbe": {
                        "exec": {"command": ["sh", "-c", "test ! -f /tmp/lab-unready"]},
                        "periodSeconds": 2,
                        "failureThreshold": 1,
                    },
                }
            )
            vols.append({"name": "switch", "emptyDir": {}})
        result.append(deploy(name, count, ps))
        result.append(
            obj(
                "PodDisruptionBudget",
                name,
                {"maxUnavailable": 1, "selector": {"matchLabels": labels(name)}},
                "policy/v1",
            )
        )
    gateway = {
        "name": "gateway",
        "image": NGINX,
        "command": ["nginx", "-c", "/lab/nginx.conf", "-g", "daemon off;"],
        "securityContext": locked(101),
        "readinessProbe": probe(8443),
        "volumeMounts": [
            {"name": "conf", "mountPath": "/lab"},
            {"name": "tls", "mountPath": "/tls", "readOnly": True},
            {"name": "tmp", "mountPath": "/tmp"},
        ],
    }
    result.append(
        deploy(
            "gateway",
            1,
            pod(
                gateway,
                volumes=[
                    {"name": "conf", "configMap": {"name": "gateway-config"}},
                    {"name": "tls", "secret": {"secretName": "gateway-tls"}},
                    {"name": "tmp", "emptyDir": {}},
                ],
            ),
        )
    )
    return result


def migration(sha):
    c = {
        "name": "migrate",
        "image": "mcmods-audit/api:" + sha[:12],
        "command": ["/app/db-initialize"],
        "imagePullPolicy": "Never",
        "args": ["-timeout", "8m"],
        "securityContext": locked(65532),
        "envFrom": [{"configMapRef": {"name": "app"}}],
        "env": app_env(),
    }
    return obj(
        "Job",
        "schema-" + sha[:12],
        {
            "backoffLimit": 0,
            "activeDeadlineSeconds": 510,
            "template": {"spec": pod(c, restartPolicy="Never")},
        },
        "batch/v1",
    )


def kind_config():
    return {
        "kind": "Cluster",
        "apiVersion": "kind.x-k8s.io/v1alpha4",
        "nodes": [
            {
                "role": "control-plane",
                "extraPortMappings": [
                    {
                        "listenAddress": "127.0.0.1",
                        "hostPort": 8443,
                        "containerPort": 30443,
                        "protocol": "TCP",
                    }
                ],
            },
            {"role": "worker"},
            {"role": "worker"},
        ],
    }


def checkout(repo, sha, directory):
    if not re.fullmatch("[0-9a-f]{40}", sha):
        raise ValueError("Expected a full Git commit ID")
    call("git", "init", "--quiet", directory)
    call(
        "git", "fetch", "--quiet", "--depth=1", "https://github.com/" + repo + ".git", sha, cwd=directory
    )
    call(
        "git",
        "-c",
        "core.autocrlf=false",
        "checkout",
        "--quiet",
        "--detach",
        "FETCH_HEAD",
        cwd=directory,
    )
    if call("git", "rev-parse", "HEAD", capture=True, cwd=directory).strip() != sha:
        raise RuntimeError("Unexpected checkout of " + repo)


def build_images(web_sha, api_sha):
    web, api = "mcmods-audit/web:" + web_sha[:12], "mcmods-audit/api:" + api_sha[:12]
    with tempfile.TemporaryDirectory(prefix="mcmods-kind-") as tmp:
        root = Path(tmp)
        checkout("mcmods-cn/mcmods-cn-frontend", web_sha, root / "web")
        source = ROOT if api_sha == API else root / "api"
        if source != ROOT:
            checkout("mcmods-cn/mcmods-cn-backend", api_sha, source)
        call(
            "docker",
            "build",
            "-t",
            web,
            "--build-arg",
            "NEXT_PUBLIC_SITE_URL=" + PUBLIC,
            "--build-arg",
            "NEXT_PUBLIC_API_BASE_URL=" + PUBLIC,
            "--build-arg",
            "NEXT_PUBLIC_CSP_CONNECT_ORIGINS=https://objects.mcmods.test:8443",
            "--build-arg",
            "NEXT_PUBLIC_CSP_IMAGE_ORIGINS=https://objects.mcmods.test:8443",
            root / "web",
        )
        call("docker", "build", "-t", api, source)
        require(source != ROOT or backend_digest() == API, "Backend changed during build")
        checkout("minio/minio", MINIO, root / "store")
        minio_build = """FROM golang:1.26.12-bookworm AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /minio .
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /minio /minio
USER 65532:65532
ENTRYPOINT ["/minio"]
"""
        call("docker", "build", "-t", IMAGES["minio"], "-f", "-", root / "store", data=minio_build)
    return [web, api, IMAGES["minio"]]


def manifest(resources):
    return json.dumps({"apiVersion": "v1", "kind": "List", "items": resources})


def apply(resources):
    k("apply", "-f", "-", data=manifest(resources))


def get_json(*args):
    return json.loads(k("get", *args, "-o", "json", capture=True))


def setup_credentials():
    import shutil

    openssl = shutil.which("openssl") or "C:/Program Files/Git/usr/bin/openssl.exe"
    keys = [ref["name"] for ref in app_env() if "valueFrom" in ref] + ["MINIO_ROOT_PASSWORD"]
    passwords = {key: secrets.token_hex(32) for key in keys}
    passwords["redis.conf"] = "dir /data\nappendonly yes\nrequirepass " + passwords["REDIS_PASSWORD"] + "\n"
    passwords["nats.conf"] = ('jetstream { store_dir: "/data" }\nhttp_port: 8222\n'
                              'authorization { user: "lab", password: "' + passwords["NATS_PASSWORD"] + '" }\n')
    credentials = obj("Secret", "lab-credentials", type="Opaque", stringData=passwords)
    with tempfile.TemporaryDirectory(prefix="lab-cert-") as tmp:
        call(
            openssl,
            "req",
            "-x509",
            "-nodes",
            "-newkey",
            "rsa:2048",
            "-sha256",
            "-days",
            "14",
            "-subj",
            "/CN=mcmods.test",
            "-addext",
            "subjectAltName=DNS:mcmods.test,DNS:objects.mcmods.test",
            "-addext",
            "basicConstraints=critical,CA:TRUE",
            "-addext",
            "keyUsage=critical,digitalSignature,keyEncipherment,keyCertSign",
            "-keyout",
            "tls.key",
            "-out",
            "tls.crt",
            cwd=tmp,
            capture=True,
        )
        tls = {key: (Path(tmp) / key).read_text() for key in ["tls.crt", "tls.key"]}
        (STATE / "ca.crt").write_text(tls["tls.crt"], encoding="ascii")
        k(
            "create",
            "-f",
            "-",
            data=manifest(
                [
                    credentials,
                    obj("Secret", "gateway-tls", type="kubernetes.io/tls", stringData=tls),
                    obj("ConfigMap", "lab-ca", data={"ca.crt": tls["tls.crt"]}),
                ]
            ),
        )
    return passwords["MINIO_ROOT_PASSWORD"]


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def local_docker():
    endpoint = (
        os.environ.get("DOCKER_HOST")
        or call(
            "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}", capture=True
        ).strip()
    )
    require(endpoint.startswith(("npipe://", "unix://")), "A local Docker socket is required.")


def up(web_sha, api_sha, target):
    local_docker()
    require(not INTENT.exists() and not KCFG.exists() and not OWNER.exists(), "Run recover or down first")
    select_cluster("mcmods-audit-" + secrets.token_hex(8))
    require(
        NAME not in call("kind", "get", "clusters", capture=True).splitlines(),
        "The lab name is in use. Run smoke, or down on the owned lab before rebuilding.",
    )
    STATE.mkdir(mode=0o700, exist_ok=True)
    require(not OWNER.exists(), "A saved ownership record exists. Verify the previous lab first.")
    with socket.socket() as test:
        test.bind(("127.0.0.1", 8443))
    images = build_images(web_sha, api_sha)
    config_file = STATE / "kind.json"
    config_file.write_text(json.dumps(kind_config()), encoding="utf-8")
    with INTENT.open("x", encoding="utf8") as stream:
        json.dump(dict(name=NAME, config=hashlib.sha256(config_file.read_bytes()).hexdigest(),
                       kubeconfig=str(KCFG.resolve())), stream)
        stream.flush()
        os.fsync(stream.fileno())
    call(
        "kind",
        "create",
        "cluster",
        "--name",
        NAME,
        "--image",
        NODE,
        "--config",
        config_file,
        "--kubeconfig",
        KCFG,
        "--wait",
        "180s",
    )
    uid = get_json("namespace", "kube-system")["metadata"]["uid"]
    OWNER.write_text(uid, encoding="ascii")
    (STATE / "pins.json").write_text(
        json.dumps({"web": web_sha, "api": api_sha, "target": target}), encoding="ascii"
    )
    call("kind", "load", "docker-image", *images, "--name", NAME)
    k("create", "namespace", NS)
    store_key = setup_credentials()
    apply(deps())
    for name in IMAGES:
        k("rollout", "status", "statefulset/" + name, "--timeout=360s")
    apply([migration(api_sha)])
    k("wait", "--for=condition=complete", "job/schema-" + api_sha[:12], "--timeout=540s")
    vip = get_json("service", "gateway")["spec"]["clusterIP"]
    apply(app_resources(web_sha, api_sha, vip, target))
    for name in ("worker", "api", "web", "gateway"):
        k("rollout", "status", "deployment/" + name, "--timeout=360s")
    create_bucket(store_key)
    object_driver(store_key).configure_lifecycle()
    smoke()


def request(path, host="mcmods.test", method="GET", body=None, headers=None):
    # Connect only to the local kind mapping, using the original SNI and HTTP authority.
    ctx = ssl.create_default_context(cafile=str(STATE / "ca.crt"))
    conn = http.client.HTTPSConnection(host, 8443, context=ctx, timeout=10)
    try:
        conn.sock = ctx.wrap_socket(
            socket.create_connection(("127.0.0.1", 8443), timeout=10), server_hostname=host
        )
        conn.request(
            method,
            path,
            body=body,
            headers={"User-Agent": "mcmods-lab/1.0", "Host": host + ":8443", **(headers or {})},
        )
        response = conn.getresponse()
        return response.status, {k.lower(): v for k, v in response.getheaders()}, response.read()
    finally:
        conn.close()


def check_body_limits():
    # With Expect, nginx decides from Content-Length before accepting the body.
    # Close after the first status line so no mutation reaches an upstream.
    ctx = ssl.create_default_context(cafile=str(STATE / "ca.crt"))
    for path, mib in (("/api/v1/site/config", 12), ("/api/site-logo", 8)):
        for extra, expected in ((0, 100), (1, 413)):
            length = mib * 1024 * 1024 + extra
            headers = (f"POST {path} HTTP/1.1\r\nHost: mcmods.test:8443\r\nContent-Length: {length}\r\n"
                       "Expect: 100-continue\r\nConnection: close\r\n\r\n")
            with socket.create_connection(("127.0.0.1", 8443), timeout=10) as raw:
                with ctx.wrap_socket(raw, server_hostname="mcmods.test") as conn:
                    conn.sendall(headers.encode("ascii"))
                    with conn.makefile("rb") as response:
                        code = int(response.readline(1024).split()[1])
                        require(code == expected, f"Gateway size mismatch for {path} at {length}")


def object_driver(secret):
    # Reached only by explicit store checks in the owned kind environment.
    sys.path.insert(0, str(ROOT / "tools" / "testing"))
    try:
        from minio_adapter import MinioAdapter
    finally:
        sys.path.pop(0)
    return MinioAdapter(request, secret, enabled=True)


def object_request(secret, method, path, data=b"", query=""):
    from urllib.parse import parse_qsl
    return object_driver(secret).request(method, path, data, dict(parse_qsl(query, keep_blank_values=True)))


def store_secret():
    value = get_json("secret", "lab-credentials")["data"]["MINIO_ROOT_PASSWORD"]
    return base64.b64decode(value).decode()


def create_bucket(secret):
    status, _, body = object_request(secret, "PUT", "/mcmods-lab")
    if status == 409 and b"BucketAlreadyOwnedByYou" in body:
        return
    require(status in (200, 204), "CreateBucket returned " + str(status))


def check_object_store():
    secret = store_secret()
    create_bucket(secret)
    name = "/mcmods-lab/probe-" + secrets.token_hex(6)
    payload = secrets.token_bytes(8192)
    status, _, _ = object_request(secret, "PUT", name, payload)
    require(status in (200, 201), "MinIO PUT failed")
    try:
        status, _, result = object_request(secret, "GET", name)
        require(status == 200 and result == payload, "MinIO read-back mismatch")
    finally:
        require(object_request(secret, "DELETE", name)[0] == 204, "MinIO smoke cleanup failed")
    status, _, data = object_request(secret, "GET", "/mcmods-lab", query="uploads=")
    require(status == 200, "ListMultipartUploads failed")
    print(
        "MinIO incomplete multipart uploads on first page:",
        len(ET.fromstring(data).findall("{*}Upload")),
    )


def sql(query):
    return k(
        "exec",
        "-i",
        "pg-0",
        "--",
        "psql",
        "-X",
        "-U",
        "mcmods",
        "-d",
        "mcmods",
        "-At",
        "-v",
        "ON_ERROR_STOP=1",
        data=query,
        capture=True,
    ).strip()


def ready_pods(name):
    slices = get_json("endpointslices", "-l", "kubernetes.io/service-name=" + name)
    return sorted(
        {
            ep["targetRef"]["name"]
            for item in slices["items"]
            for ep in item.get("endpoints", [])
            if ep.get("conditions", {}).get("ready") and not ep["conditions"].get("terminating")
        }
    )


def run_checks():
    source = Path(__file__).with_name("checks.sql").read_text(encoding="utf-8-sig")
    command = [
        "exec",
        "-i",
        "pg-0",
        "--",
        "psql",
        "-X",
        "-U",
        "mcmods",
        "-d",
        "mcmods",
        "-v",
        "ON_ERROR_STOP=1",
    ]
    k(*command, data=source.replace("__GENERATION__", str(GENERATION)))


def wait_for(fn, seconds, description):
    deadline = time.monotonic() + seconds
    last = None
    while time.monotonic() < deadline:
        try:
            if fn():
                return
        except (OSError, subprocess.CalledProcessError, http.client.HTTPException) as exc:
            last = type(exc).__name__
        time.sleep(2)
    raise RuntimeError(f"Deadline for {description}, last exception {last}")


def search_state(state):
    pods = ready_pods("api")
    if not pods or len(pods) != get_json("deployment", "api")["spec"]["replicas"]:
        return False
    for name in pods:
        path = f"/api/v1/namespaces/{NS}/pods/{name}:8080/proxy/ready"
        data = json.loads(k("get", "--raw", path, capture=True))
        if data["data"]["dependencies"]["search"] != state:
            return False
    return True


def metrics_state():
    samples = []
    for role in ("api", "worker"):
        pods = get_json("pods", "-l", "app=" + role)["items"]
        if len(pods) != get_json("deployment", role)["spec"]["replicas"]:
            return False
        for pod in pods:
            name = pod["metadata"]["name"]
            path = f"/api/v1/namespaces/{NS}/pods/{name}:9090/proxy/metrics"
            text = k("get", "--raw", path, "--request-timeout=5s", capture=True)
            if "mcmods_ready 1" not in text.splitlines():
                return False
            samples.append("mcmods_snapshot_up 1" in text.splitlines())
    return sum(samples) == 1


TASKS = {
    "mcmods-ai-workers": "ai.tasks",
    "mcmods-notification-workers": "notifications.events",
    "mcmods-favorite-export-workers": "favorite.modpack-export.tasks",
    "mcmods-project-update-workers": "project.update.notifications",
    "mcmods-export-import-workers": "export.import.requested",
    "mcmods-mod-metadata-import-workers": "mods.metadata.import",
    "mcmods-blueprint-workers": "blueprints.convert",
    "mcmods-comment-log-workers": "comments.log-attachments",
}


def queue_ready(report):
    prefix, stream = CONF["NATS_SUBJECT_PREFIX"], "MCMODS_TASKS"
    expected = {stream: {k: prefix + "." + v for k,v in TASKS.items()},
                stream + "_DLQ": {prefix + "-dead-letter-recovery": prefix + ".dead-letter.>",
                                  prefix + "-max-deliveries": "$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES." + stream + ".>"}}
    for account in report.get("account_details", []):
        streams = {s["name"]: s for s in account.get("stream_detail", [])}
        if all({(c["name"], c.get("config", {}).get("filter_subject"), c.get("config", {}).get("ack_policy"))
                for c in streams.get(name, {}).get("consumer_detail", [])} ==
               {(durable, subject, "explicit") for durable, subject in consumers.items()}
               for name, consumers in expected.items()):
            return True
    return False


def smoke():
    check_owner()
    pins = json.loads((STATE / "pins.json").read_text())
    for name in ("web", "api"):
        expected = get_json("deployment", name)["spec"]["replicas"]
        require(expected > 0 and len(ready_pods(name)) == expected, name + " not fully Ready")
    wait_for(lambda: request("/api/v1/site/config")[0] == 200, 90, "GET site config")
    if pins["target"]:
        for web in ready_pods("web"):
            for path in ("live", "ready"):
                k("get", "--raw", f"/api/v1/namespaces/{NS}/pods/{web}:3000/proxy/api/{path}", capture=True)
    for path in ["/", "/authentication-write-config"]:
        code, headers, data = request(path)
        require(code == 200, f"{path} returned {code}")
        content = data.lower() + json.dumps(headers).lower().encode()
        require(
            not any(
                s in content
                for s in (b".svc.cluster.local", b"http://api:8080", b"internal_api_base_url")
            ),
            "Possible internal URL in " + path,
        )
        if path == "/authentication-write-config":
            require(json.loads(data)["apiBaseURL"] == PUBLIC, "Public API build variable mismatch")
    require(
        sql("select generation from public.schema_metadata where singleton;") == str(GENERATION),
        "Schema baseline mismatch",
    )
    require(
        k(
            "exec",
            "redis-0",
            "--",
            "sh",
            "-c",
            'REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli PING',
            capture=True,
        ).strip()
        == "PONG",
        "Redis ping failed",
    )
    js_url = "/api/v1/namespaces/" + NS + "/pods/nats-0:8222/proxy/jsz?accounts=true&streams=true&consumers=true&config=true"

    def stream_ready():
        js = json.loads(k("get", "--raw", js_url, capture=True))
        return queue_ready(js)

    wait_for(stream_ready, 120, "JetStream task and dead-letter streams + 8 task consumers + recovery and advisory consumers")
    typesense_url = "/api/v1/namespaces/" + NS + "/pods/typesense-0:8108/proxy/health"
    require(
        json.loads(k("get", "--raw", typesense_url, capture=True)).get("ok"), "Typesense unavailable"
    )
    wait_for(lambda: search_state("ready"), 150, "every API independently verified projections")
    workers = get_json("deployment", "worker")
    require(workers["status"].get("readyReplicas", 0) == workers["spec"]["replicas"] > 0,
            "worker not ready")
    wait_for(metrics_state, 65, "one fresh global sample among API and worker pods")
    require(request("/metrics")[0] == 404, "metrics exposed through public gateway")
    check_object_store()
    run_checks()
    print("Lab smoke passed. Browser address:", PUBLIC, " Certificate:", STATE / "ca.crt")


def recover_identity():
    intent = json.loads(INTENT.read_text())
    require(intent["name"] == NAME and intent["kubeconfig"] == str(KCFG.resolve()) and not KCFG.is_symlink()
            and intent["config"] == hashlib.sha256((STATE / "kind.json").read_bytes()).hexdigest(),
            "Creation intent mismatch")
    nodes = call("kind", "get", "nodes", "--name", NAME, capture=True).splitlines()
    expected = {NAME + suffix for suffix in ("-control-plane", "-worker", "-worker2")}
    require(nodes and set(nodes) <= expected and NAME + "-control-plane" in nodes, "Unrecognized cluster nodes")
    for node in nodes:
        label = call("docker", "inspect", "--format",
                     '{{index .Config.Labels "io.x-k8s.kind.cluster"}}', node, capture=True).strip()
        require(label == NAME, "Unexpected Docker node owner")
    if not KCFG.exists():
        call("kind", "export", "kubeconfig", "--name", NAME, "--kubeconfig", KCFG)
    uid = get_json("namespace", "kube-system")["metadata"]["uid"]
    require(uid and (not OWNER.exists() or OWNER.read_text().strip() == uid), "Stale cluster UID")
    return uid


def down(recover=False):
    local_docker()
    require(recover or OWNER.exists(), "Missing UID. Use recover for an interrupted creation.")
    uid = recover_identity()
    with tempfile.TemporaryDirectory() as tmp:
        fresh = Path(tmp) / "current"
        call("kind", "export", "kubeconfig", "--name", NAME, "--kubeconfig", fresh)
        fresh_uid = call(
            "kubectl",
            "--kubeconfig",
            fresh,
            "--context",
            CTX,
            "get",
            "namespace",
            "kube-system",
            "-o",
            "jsonpath={.metadata.uid}",
            capture=True,
        )
        require(fresh_uid.strip() == uid, "Docker cluster UID mismatch")
    call("kind", "delete", "cluster", "--name", NAME, "--kubeconfig", KCFG)
    require(
        NAME not in call("kind", "get", "clusters", capture=True).splitlines(),
        "Owned cluster still exists",
    )
    for path in (KCFG, STATE / "ca.crt", STATE / "kind.json", STATE / "pins.json", OWNER, INTENT):
        path.unlink(missing_ok=True)


def snapshots():
    apps = app_resources(WEB, "working-tree", "10.96.0.200", False)
    return {"dependencies.yaml": deps(), "apps.yaml": apps[1:-1], "gateway.yaml": [apps[0], apps[-1]],
            "kind.yaml": [kind_config()]}


def write_snapshots():
    import yaml
    class Dumper(yaml.SafeDumper):
        def ignore_aliases(self, data):
            return True

    def string(dumper, value):
        return dumper.represent_scalar("tag:yaml.org,2002:str", value, style="|" if "\n" in value else None)
    Dumper.add_representer(str, string)
    for name, items in snapshots().items():
        path = ROOT / "deploy/overlays/local-dev" / name
        path.write_text(yaml.dump_all(items, Dumper=Dumper, sort_keys=False), encoding="utf8", newline="\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["render", "snapshot", "up", "smoke", "check", "down", "recover"])
    parser.add_argument(
        "--target", action="store_true", help="Use new web HTTP probes on a patched build."
    )
    parser.add_argument("--web-sha", default=WEB)
    parser.add_argument("--api-sha", default=API)
    args = parser.parse_args()
    require(re.fullmatch("[a-f0-9]{40}", args.web_sha) and
            (args.api_sha == API or re.fullmatch("[a-f0-9]{40}", args.api_sha)), "invalid image pin")
    if args.command in ("check", "smoke", "down", "recover"):
        select_saved_cluster()
    if args.command == "snapshot":
        write_snapshots()
    elif args.command == "render":
        print(
            manifest(
                deps()
                + [migration(args.api_sha)]
                + app_resources(args.web_sha, args.api_sha, "10.96.0.200", args.target)
            )
        )
    elif args.command == "up":
        require(
            not args.target or args.web_sha != WEB, "--target needs a commit with the new web probes"
        )
        up(args.web_sha, args.api_sha, args.target)
    elif args.command == "smoke":
        smoke()
    elif args.command == "check":
        check_owner()
        run_checks()
    else:
        down(recover=args.command == "recover")


if __name__ == "__main__":
    main()
