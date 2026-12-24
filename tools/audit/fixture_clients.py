"""Read-only clients restricted to provisioned fixture identities."""
import json
import os
import pathlib
import re
import selectors
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from contextlib import contextmanager


def load(path):
    return json.loads(path.read_text())


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, response, code, message, headers, new_url):
        return None


def origin(raw, scheme):
    parsed = urllib.parse.urlsplit(raw)
    if not (parsed.scheme == scheme and parsed.hostname == '127.0.0.1' and parsed.port):
        raise ValueError('Invalid fixture loopback origin')
    if not (parsed.username is None and parsed.password is None and parsed.path in ('', '/') and not parsed.query and not parsed.fragment):
        raise ValueError('Expected a bare origin without credentials')
    return parsed.scheme + '://' + parsed.netloc



def owned_sql(runtime):
    schema = runtime["ownedSchema"]
    if not re.fullmatch(r"mcmods_audit_[0-9a-f]{16}", schema):
        raise ValueError("Invalid owned schema")
    environment = dict(os.environ)
    for key in ['DOCKER_HOST', 'DOCKER_CONTEXT', 'DOCKER_TLS', 'DOCKER_TLS_VERIFY', 'DOCKER_CERT_PATH']:
        environment.pop(key, None)
    environment["PGOPTIONS"] = "-c default_transaction_read_only=on"
    docker = ['docker' , '--host=unix:///var/run/docker.sock']
    sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[1] / 'testing'))
    import isolated_environment
    lab = pathlib.Path(os.environ['MCMODS_AUDIT_OWNED_ENV_DIR'])
    if not (lab.is_absolute()):
        raise ValueError('Lab path must be absolute')
    record = isolated_environment.read_resource_record(lab)
    container = record['containers']['postgres']
    description = isolated_environment.verify_container(container, record['owner'])
    binding = runtime["databaseBinding"]
    ports = description['NetworkSettings']['Ports']['5432/tcp']
    if not (ports == [{'HostIp': '127.0.0.1', 'HostPort': str(binding['port'])}] and binding['host'] == '127.0.0.1'):
        raise ValueError('Database port is not the bound loopback port')
    env_cfg = load(lab / 'environment.json')
    control = urllib.parse.urlsplit(env_cfg['DATABASE_URL'])
    if not (control.scheme in ('postgres', 'postgresql') and control.hostname == binding['host'] and control.port == binding['port']):
        raise ValueError('Database connection endpoint mismatch')
    if not (control.username == binding['role'] == binding['owner'] and control.path == '/' + record['database']):
        raise ValueError('Database role or database name mismatch')
    database_name = binding['name']
    if not (database_name == record['database'] or re.fullmatch(r'test_mcmods_journey_[0-9a-f]{16}', database_name)):
        raise ValueError('Unrecognized fixture database name')
    command = docker + ['exec','-i','-e','PGOPTIONS',container,'psql','-U',binding['role'],'-d',database_name,'-X','-qAt','-v','ON_ERROR_STOP=1']
    def sql(statement):
        run = subprocess.run(command, timeout=30, input=statement, capture_output=True, text=True, env=environment)
        if run.returncode:
            raise AssertionError('Exact owned read-only PostgreSQL query failed: ' + run.stderr[-1000:])
        return run.stdout.strip()

    db_oid, db_owner, db_marker = sql("select oid,pg_get_userbyid(datdba),coalesce(shobj_description(oid,'pg_database'),'') from pg_database where datname=current_database()").split('|', 2)
    if not (int(db_oid) == binding['oid'] and db_owner == binding['owner']):
        raise ValueError('Database OID or owner mismatch')
    if database_name != record['database']:
        if not (re.fullmatch('owned-export-journey-' + database_name.removeprefix('test_mcmods_journey_') + '[0-9a-f]{16}', db_marker)):
            raise ValueError('Export journey database ownership marker mismatch')
    owner, marker = sql(f"select pg_get_userbyid(nspowner),obj_description(oid,'pg_namespace') from pg_namespace where nspname='{schema}'").split('|', 1)
    if not (owner == binding['role'] and re.fullmatch('mcmods-owned-test:' + schema.removeprefix('mcmods_audit_') + '[0-9a-f]{16}', marker)):
        raise ValueError('Schema ownership marker mismatch')

    return sql, command, environment


@contextmanager
def poll_session(command, environment, deadline):
    proc = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=environment, bufsize=0)
    def query(sql):
        proc.stdin.write((sql + "\n").encode())
        data = bytearray()
        with selectors.DefaultSelector() as selector:
            selector.register(proc.stdout, selectors.EVENT_READ)
            end = min(deadline, time.monotonic() + 12)
            while not data.endswith(b"\n"):
                if not selector.select(max(0, end - time.monotonic())):
                    raise TimeoutError("Status query exceeded deadline")
                part = os.read(proc.stdout.fileno(), 65536)
                if not part or len(data) + len(part) > 1024 * 1024:
                    raise ValueError("Invalid status response")
                data.extend(part)
        return json.loads(data)
    try:
        yield query
    finally:
        proc.stdin.close()
        try:
            proc.wait(timeout=3)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
        proc.stdout.close()
        if proc.returncode:
            raise RuntimeError("Status observation client failed")


def read_api(runtime, path, asset=False):
    api = origin(runtime["apiOrigin"], "http")
    if not path.startswith("/api/v1/") or any(c in path for c in ("\r", "\n", "#", "\\")):
        raise ValueError("Invalid API path")
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    try:
        response = opener.open(api + path, timeout=10)
    except urllib.error.HTTPError as error:
        with error:
            if not asset or error.code not in (301, 302, 303, 307, 308):
                raise
            target = error.headers["Location"]
            expected = origin(runtime["internalOSSOrigin"], "http")
            if not target or urllib.parse.urlsplit(target)._replace(path="", query="", fragment="").geturl() != expected:
                raise ValueError("Unapproved storage redirect")
        response = opener.open(target, timeout=10)
    with response:
        data = response.read(8 * 1024 * 1024 + 1)
        if response.status != 200 or len(data) > 8 * 1024 * 1024:
            raise ValueError("Unexpected status or body size")
        return data


def check_assets(items):
    if (len(items) != 4 or {x["purpose"] for x in items} != {"background", "item", "fluid", "mekanism_gas"}
            or len({x["path"] for x in items if x["path"]}) != 4):
        raise ValueError("Expected four distinct geometry assets")


def check_recipes(actual, expected, count):
    if len(actual) != count or len(set(actual)) != count or len(expected) != count or set(actual) != set(expected):
        raise ValueError("Recipe page membership mismatch")


def jetstream_info(runtime, subject):
    parsed = urllib.parse.urlsplit(runtime['natsURL'])
    if not (parsed.scheme == 'nats' and parsed.hostname == '127.0.0.1' and parsed.port and not parsed.username and not parsed.password):
        raise ValueError('Invalid owned NATS endpoint')
    if not (re.fullmatch(r'\$JS\.API\.(STREAM\.INFO\.[A-Za-z0-9_-]+|CONSUMER\.INFO\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+)', subject)):
        raise ValueError('Unexpected NATS information subject')
    inbox = '_INBOX.mcmods_final_readonly_' + uuid.uuid4().hex
    with socket.create_connection(('127.0.0.1', parsed.port), timeout=5) as connection:
        stream = connection.makefile('rb')
        info = stream.readline(65536)
        if not (info.startswith(b'INFO ')):
            raise ValueError('Missing NATS INFO response')
        server = json.loads(info[5:])
        if not (server['server_id'] == runtime['natsServerID'] and not server.get('auth_required', False)):
            raise ValueError('NATS server identity mismatch')
        connection.sendall(('CONNECT {"verbose":false,"pedantic":false,"lang":"python","version":"audit-owned","name":"mcmods-final-readonly"}\r\nSUB ' + inbox + ' 1\r\nPUB ' + subject + ' ' + inbox + ' 0\r\n\r\n').encode())
        for _ in range(16):
            line = stream.readline(65536)
            if line == b'PING\r\n':
                connection.sendall(b'PONG\r\n')
            elif line.startswith(b'MSG '):
                parts = line.decode().strip().split()
                if not (parts[1] == inbox and 0 < int(parts[-1]) < 1 << 20):
                    raise ValueError('Unexpected inbox or message size')
                body = stream.read(int(parts[-1]))
                if not (stream.read(2) == b'\r\n'):
                    raise ValueError('Malformed NATS frame terminator')
                result = json.loads(body)
                if not ('error' not in result):
                    raise ValueError('NATS returned an error')
                return result
            else:
                if not (line in (b'+OK\r\n', b'PONG\r\n')):
                    raise ValueError('Unexpected owned broker protocol response')
    raise AssertionError('Owned JetStream read-only API response missing')

