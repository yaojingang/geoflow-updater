#!/usr/bin/env python3
"""Exercise an installed signed candidate on an empty GitHub-hosted Linux VM."""
import argparse
import base64
from copy import copy
import hashlib
import hmac
import http.client
import http.cookiejar
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socket
import struct
import subprocess
import sys
import time
import traceback
import urllib.parse
import urllib.request

import yaml

ROOT = Path('/opt/geoflow-planned-rehearsal')
STATE = Path('/var/lib/geoflow-updater')
INSTANCE = STATE / 'instances/primary'
FAULT = STATE / 'planned-rehearsal-fault.json'
MARKER = STATE / 'planned-rehearsal-hit.json'
RESTORE_FAULT = STATE / 'planned-rehearsal-block-restore'
RESTORE_ATTEMPTS = STATE / 'planned-rehearsal-restore-attempts.jsonl'
BACKUPS = Path('/var/backups/geoflow-updater/primary')
SOCKET = '/run/geoflow-updater/geoflow-updater.sock'
REPO = Path(__file__).resolve().parent.parent
CONTROL = STATE / 'recovery-control/primary'
PUBLIC_URL = 'http://localhost:18080'
# The stable release that tuf/repository currently publishes. Move this forward
# after every publication; a stale value stops all upgrade and crash scenarios.
LEGACY_BASELINE = {
    'schema_version': 3, 'minimum_updater_protocol': 5, 'release_sequence': 4, 'version': '3.2.1',
    'source_commit': '4bac61bd8c574a1878e3750ae0f59fd22bb28746',
    'app_image': 'ghcr.io/yaojingang/geoflow-app@sha256:9bf302be10af82b51351725cb2e68caffd94a25ebcd894b24dfa736186725139',
    'upgrade_plan_target': 'releases/3.2.1/upgrade-plan.json',
}
CRASH_STAGES = {
    'retain-assets': False, 'quiesce': False, 'scheduler-freeze': False, 'backup': False,
    'upgrade': True, 'layout': True, 'candidate': True, 'switch': True,
    'workers': True, 'observe': True, 'recovery-backoff': True,
}
MODES = ('upgrade', 'install', 'online', 'enrollment')
SCENARIOS = (*MODES, 'failed-upgrade', *('crash-' + stage for stage in CRASH_STAGES))
BACKGROUND_ROLES = {
    'queue', 'knowledge-queue', 'scheduler', 'reverb', 'ai-quality-queue',
    'ai-quality-backfill-queue', 'ai-quality-deadlines-queue', 'ai-optimization-queue',
    'generation-queue', 'harness',
}
QUEUE_PROBE_KEY = 'geoflow-rehearsal:queues:release-acceptance:delayed'
QUEUE_PROBE_VALUE = 'geoflow-rehearsal-held-payload'


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def sha(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def read_json(path):
    return json.loads(Path(path).read_text())


def target(repository, name):
    timestamp = read_json(repository / 'metadata/timestamp.json')
    snapshot_version = timestamp['signed']['meta']['snapshot.json']['version']
    snapshot = read_json(repository / f'metadata/{snapshot_version}.snapshot.json')
    version = snapshot['signed']['meta']['targets.json']['version']
    metadata = read_json(repository / f'metadata/{version}.targets.json')
    digest = metadata['signed']['targets'][name]['hashes']['sha256']
    relative = Path(name)
    path = repository / 'targets' / relative.parent / (digest + '.' + relative.name)
    require(sha(path) == digest, 'Recorded signed target hash differs: ' + name)
    return path


def unmanaged_compose(compose, baseline):
    # YAML loading expanded the legacy anchor; its unused image variable would
    # otherwise still require managed release.env during Compose interpolation.
    compose.pop('x-app-base', None)
    app = compose['services']['app']
    app['command'] = ['php-fpm', '-F']
    app.pop('group_add', None)
    app['environment'] = {key: value for key, value in app['environment'].items() if not key.startswith('GEOFLOW_UPDATER_')}
    app['volumes'] = [volume for volume in app['volumes'] if '/run/geoflow-updater' not in volume and
                      '/run/secrets/geoflow-updater-control-token' not in volume]
    for name, service in compose['services'].items():
        service.pop('build', None)
        if name == 'postgres':
            service['image'] = baseline['postgres_images']['18']
        elif name == 'redis':
            service['image'] = baseline['redis_images']['8']
            service['volumes'] = ['./docker-data/prod/redis:/data']
        elif name == 'web':
            service['image'] = baseline['web_image']
        else:
            service['image'] = baseline['app_image']
            service.setdefault('environment', {}).update(AUTO_MIGRATE='false', AUTO_INSTALL_ONCE='false')
    return compose


class UnixConnection(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(SOCKET)


class Rehearsal:
    def __init__(self, args):
        self.args = args
        self.candidate = Path(args.candidate).resolve()
        self.evidence = Path(args.evidence).resolve()
        self.identity = read_json(self.candidate / 'candidate.json')
        self.manifest = read_json(self.candidate / 'targets-source/releases/current.json')
        self.checks = []
        self.secrets = []
        self.factors = {}
        self.counters = {}
        self.server = None
        self.owns_evidence = False
        self.installed = False
        self.current = 'bootstrap'
        self.environment = dict(os.environ)
        self.environment.update({
            'GEOFLOW_UPDATER_ALLOW_CANDIDATE_REPOSITORY': '1',
            'GEOFLOW_UPDATER_TUF_METADATA_URL': 'https://127.0.0.1:18443/metadata',
            'GEOFLOW_UPDATER_TUF_TARGETS_URL': 'https://127.0.0.1:18443/targets',
        })
        self.reset_browser()

    def reset_browser(self):
        self.cookies = http.cookiejar.CookieJar()
        self.browser = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.cookies))

    def mask(self, value):
        if value and value not in self.secrets:
            self.secrets.append(value)
            print('::add-mask::' + value, flush=True)
        return value

    def redact(self, text):
        for value in sorted(self.secrets, key=len, reverse=True):
            text = text.replace(value, '[REDACTED]')
        return text

    def save(self, name, value):
        text = value if isinstance(value, str) else json.dumps(value, indent=2, default=str)
        (self.evidence / name).write_text(self.redact(text))

    def run(self, *args, input=None, check=True, timeout=1800, log=True):
        result = subprocess.run(list(map(str, args)), input=input, text=True, capture_output=True,
                                env=self.environment, timeout=timeout)
        if log:
            with (self.evidence / 'commands.log').open('a') as stream:
                stream.write(self.redact(result.stdout + result.stderr))
        if check and result.returncode:
            raise RuntimeError(f'{Path(str(args[0])).name} failed ({result.returncode}): '
                               + self.redact(result.stderr[-2500:] or result.stdout[-2500:]))
        return result.stdout.strip()

    def record(self, name, detail):
        self.checks.append({'id': name, 'status': 'pass', 'evidence': detail})
        print(f'[planned-host] PASS {name}', flush=True)

    def config(self):
        return yaml.safe_load((INSTANCE / 'instance.yml').read_text())

    def compose(self, *args, config=None):
        config = config or self.config()
        return self.run('/usr/bin/docker', 'compose', '--env-file', ROOT / '.env.prod',
                        '--env-file', config['environment_file'], '-f', config['compose_file'], *args)

    def container(self, service):
        ids = self.run('/usr/bin/docker', 'ps', '--filter', 'label=com.docker.compose.service=' + service,
                       '--format', '{{.ID}}', log=False).splitlines()
        require(len(ids) == 1, 'Expected exactly one running ' + service)
        return ids[0]

    def query(self, sql):
        return self.run('/usr/bin/docker', 'exec', '-i', self.container('postgres'), 'sh', '-ec',
                        'exec psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -v ON_ERROR_STOP=1', input=sql, log=False)

    def redis(self, *args):
        return self.run('/usr/bin/docker', 'exec', self.container('redis'), 'sh', '-ec',
                        'exec redis-cli --no-auth-warning -a "${REDIS_PASSWORD:-}" "$@"', 'rehearsal', *args, log=False)

    def api(self, method, endpoint, payload=None, scope=None, expected=200, protocol=1):
        token = self.mask((INSTANCE / 'control.token').read_text().strip())
        headers = {'Authorization': 'Bearer ' + token}
        if scope:
            while int(time.time()) // 30 <= self.counters.get(scope, 0):
                time.sleep(1)
            counter = int(time.time()) // 30
            self.counters[scope] = counter
            key = base64.b32decode(self.factors[scope] + '=' * (-len(self.factors[scope]) % 8))
            digest = hmac.new(key, struct.pack('>Q', counter), hashlib.sha1).digest()
            offset = digest[-1] & 15
            code = f'{(struct.unpack(">I", digest[offset:offset+4])[0] & 0x7fffffff) % 1000000:06d}'
            headers['X-GEOFlow-Updater-Authorization'] = self.mask(code)
        body = None
        if payload is not None:
            headers['Content-Type'] = 'application/json'
            body = json.dumps(payload)
        connection = UnixConnection('localhost', timeout=1500)
        try:
            connection.request(method, f'/v{protocol}/instances/primary/' + endpoint, body, headers)
            response = connection.getresponse()
            data = json.loads(response.read())
            require(response.status == expected, f'{method} {endpoint}: HTTP {response.status}: {data}')
            return data
        finally:
            connection.close()

    def wait(self, predicate, label, timeout=1800):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            result = predicate()
            if result:
                return result
            time.sleep(1)
        raise RuntimeError('Timed out waiting for ' + label)

    def operation(self, identity, statuses, label):
        def finished():
            try:
                operation = self.api('GET', 'operations/current')
            except (ConnectionError, FileNotFoundError, socket.timeout):
                return None
            require(operation['id'] == identity, 'Unexpected operation identity')
            if operation['status'] == 'recovery_required' or operation.get('completed_at'):
                self.save('operation-' + label + '.json', operation)
                require(operation['status'] in statuses, label + ': ' + json.dumps(operation))
                return operation
            return None
        return self.wait(finished, label)

    def mutate(self, endpoint, scope, payload=None, label=None):
        operation = self.api('POST', endpoint, payload, scope, expected=202)
        return self.operation(operation['id'], ['succeeded'], label or endpoint)

    def healthy(self, label):
        report = json.loads(self.run('geoflow-updater', 'doctor', '--instance', 'primary', '--json'))
        self.save('doctor-' + label + '.json', report)
        require(report['status'] == 'pass', 'Doctor failed: ' + label)
        self.public_health()

    def verify_candidate_services(self):
        roles = set(self.run('/usr/bin/docker', 'ps', '--format',
                             '{{.Label "com.docker.compose.service"}}', log=False).splitlines())
        require(BACKGROUND_ROLES <= roles, 'Candidate services are not running: ' + ', '.join(sorted(BACKGROUND_ROLES - roles)))
        foreign = self.run('/usr/bin/docker', 'exec', self.container('app'), 'find', '/var/www/html/storage', '!', '-user', '33')
        require(not foreign, 'The application does not own its storage files')
        for prefix in ['', '/index.php']:
            try:
                with urllib.request.urlopen(PUBLIC_URL + prefix + '/internal/ai-harness/sessions', timeout=15) as response:
                    status = response.status
            except urllib.error.HTTPError as error:
                status = error.code
            require(status == 404, 'Internal AI workspace callbacks are reachable through the public ingress')

    def public_health(self):
        with urllib.request.urlopen(PUBLIC_URL + '/up', timeout=15) as response:
            require(response.status == 200, 'Public health failed')

    def login(self, password, *, read_only=False, label='login'):
        url = PUBLIC_URL + '/geo_admin/login'
        with self.browser.open(url, timeout=30) as response:
            html = response.read().decode()
        csrf = re.search(r'name="_token"[^>]*value="([^"]+)"', html)
        require(csrf is not None, 'Login CSRF token missing')
        self.mask(csrf[1])
        data = urllib.parse.urlencode({'_token': csrf[1], 'username': 'admin', 'password': password}).encode()
        with self.browser.open(urllib.request.Request(url, data=data), timeout=30) as response:
            require(response.status == 200 and '/login' not in response.url, 'Administrator login failed')
        for cookie in self.cookies:
            self.mask(cookie.value)
        if read_only:
            with self.browser.open(PUBLIC_URL + '/geo_admin/dashboard', timeout=30) as response:
                require(response.status == 200 and urllib.parse.urlparse(response.url).path == '/geo_admin/dashboard',
                        'New administrator session cannot read the restored dashboard')
        else:
            self.session(label)

    def core_api(self, method, endpoint, *, payload=None, token=None, epoch=None, expected=200):
        headers = {'Accept': 'application/json'}
        if epoch is not None:
            headers['X-GEOFlow-Recovery-Epoch'] = epoch
        if token is not None:
            headers['Authorization'] = 'Bearer ' + token
        data = None
        if payload is not None:
            headers['Content-Type'] = 'application/json'
            data = json.dumps(payload).encode()
        request = urllib.request.Request(PUBLIC_URL + '/api/v1/' + endpoint, data=data, headers=headers, method=method)
        try:
            response = urllib.request.urlopen(request, timeout=30)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            require(response.status == expected, f'Core {method} {endpoint}: expected HTTP {expected}, got {response.status}')
            return json.loads(response.read())

    def core_token(self):
        result = self.core_api('POST', 'auth/login', payload={'username': 'admin', 'password': self.admin_password})
        token = result.get('data', {}).get('token')
        require(result.get('success') is True and isinstance(token, str) and token, 'Core login did not issue a token')
        return self.mask(token)

    def assert_session_rejected(self, browser, message):
        with browser.open(PUBLIC_URL + '/geo_admin/dashboard', timeout=30) as response:
            require(urllib.parse.urlparse(response.url).path == '/geo_admin/login', message)

    def session(self, label, record=True):
        with self.browser.open('http://localhost:18080/geo_admin/system-updates', timeout=30) as response:
            require(response.status == 200 and '/system-updates' in response.url, 'Authenticated session unavailable: ' + label)
            require('name="current_admin_password"' in response.read().decode(), 'Update authorization controls missing')
        for cookie in self.cookies:
            self.mask(cookie.value)
        if record:
            self.record('session-' + label, 'Real administrator HTTP session reaches the protected update center')

    def setup(self):
        require(os.geteuid() == 0, 'Run through sudo on a disposable GitHub runner')
        require(os.environ.get('GITHUB_ACTIONS') == 'true' and
                os.environ.get('RUNNER_ENVIRONMENT') == 'github-hosted' and
                os.environ.get('GITHUB_REPOSITORY') == 'yaojingang/geoflow-updater',
                'This rehearsal is restricted to disposable repository GitHub-hosted runners')
        occupied = [path for path in [ROOT, STATE, Path('/var/backups/geoflow-updater'),
            Path('/usr/local/sbin/geoflow-updater'), Path('/etc/systemd/system/geoflow-updater.service'),
            Path('/etc/systemd/system/geoflow-updater.service.d'), Path('/usr/local/lib/geoflow-planned-rehearsal'),
            Path('/run/geoflow-updater'), Path('/usr/local/share/ca-certificates/geoflow-planned-rehearsal.crt')]
            if path.exists() or path.is_symlink()]
        require(not occupied, 'An existing installation must not be touched: ' + ', '.join(map(str, occupied)))
        unit = subprocess.run(['systemctl', 'show', '-p', 'LoadState', '--value', 'geoflow-updater.service'], capture_output=True, text=True)
        require(unit.stdout.strip() == 'not-found', 'An existing updater unit must not be touched')
        expected_evidence = REPO / 'rehearsal/host-evidence' / (self.args.platform + '-' + self.args.scenario)
        require(self.evidence == expected_evidence and expected_evidence.parent.resolve() == expected_evidence.parent,
                'Evidence must stay in the workflow-owned directory')
        parent_stat = expected_evidence.parent.stat()
        require((parent_stat.st_uid, parent_stat.st_gid) == (int(os.environ['SUDO_UID']), int(os.environ['SUDO_GID'])),
                'Evidence parent must be owned by the invoking runner')
        require(not self.evidence.exists(), 'Evidence directory already exists')
        expected = {'linux-amd64': 'x86_64', 'linux-arm64': 'aarch64'}
        require(self.args.platform in expected and os.uname().machine == expected[self.args.platform], 'Native architecture mismatch')
        require(self.manifest['schema_version'] == 3 and self.manifest['minimum_updater_protocol'] == 5,
                'A schema-3 protocol-5 candidate is required')
        require(str(self.identity['candidate_run_id']) == os.environ['CANDIDATE_RUN_ID'], 'Candidate identity mismatch')
        require(sha(self.candidate / 'targets-source/releases/current.json') == self.identity['targets']['release_manifest_sha256'],
                'Candidate manifest checksum mismatch')
        self.evidence.mkdir(parents=True, mode=0o700)
        self.owns_evidence = True
        require(not self.run('/usr/bin/docker', 'ps', '-aq'), 'The disposable Docker daemon must start empty')
        self.save('candidate.json', self.identity)
        arch = self.args.platform.removeprefix('linux-')
        archive = self.candidate / f'dist/geoflow-updater_{self.identity["updater"]["version"]}_linux_{arch}.tar.gz'
        require(sha(archive) == self.identity['updater']['archives'][self.args.platform], 'Archive checksum mismatch')
        archive_root = self.evidence.parent / ('archive-' + self.args.scenario)
        archive_root.mkdir(mode=0o700)
        self.run('tar', '-xzf', archive, '-C', archive_root)
        self.run('bash', archive_root / 'packaging/scripts/install.sh')
        self.installed = True
        require(self.run('geoflow-updater', 'version') == self.identity['updater']['version'], 'Installed binary version differs')
        self.tls = self.evidence.parent / ('tls-' + self.args.scenario)
        self.tls.mkdir(mode=0o700)
        self.run('openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2', '-sha256',
                 '-subj', '/CN=GEOFlow planned rehearsal', '-addext', 'subjectAltName=IP:127.0.0.1',
                 '-keyout', self.tls / 'server.key', '-out', self.tls / 'server.crt')
        shutil.copyfile(self.tls / 'server.crt', '/usr/local/share/ca-certificates/geoflow-planned-rehearsal.crt')
        self.run('update-ca-certificates')
        wrapper_dir = Path('/usr/local/lib/geoflow-planned-rehearsal')
        wrapper_dir.mkdir(mode=0o755)
        shutil.copyfile(REPO / 'scripts/planned-rehearsal-docker.py', wrapper_dir / 'docker')
        (wrapper_dir / 'docker').chmod(0o755)
        self.environment['PATH'] = str(wrapper_dir) + ':' + self.environment['PATH']
        dropin = Path('/etc/systemd/system/geoflow-updater.service.d')
        dropin.mkdir(exist_ok=True)
        (dropin / 'planned-rehearsal.conf').write_text('[Service]\n' + ''.join(
            f'Environment={key}={value}\n' for key, value in self.environment.items()
            if key.startswith('GEOFLOW_UPDATER_') or key == 'PATH'))
        (dropin / 'planned-rehearsal.conf').chmod(0o600)
        self.run('systemctl', 'daemon-reload')
        self.record('native-candidate-install', 'Verified candidate archive installed through its systemd installer')

    def repository(self, path):
        if self.server:
            self.server.terminate()
            self.server.wait(timeout=10)
        output = (self.evidence / 'repository.log').open('a')
        self.server = subprocess.Popen([sys.executable, str(REPO / 'scripts/serve-rehearsal-repository.py'),
            '--directory', str(path), '--certificate', str(self.tls / 'server.crt'),
            '--private-key', str(self.tls / 'server.key'), '--port', '18443'], stdout=output, stderr=output)
        output.close()
        def ready():
            result = subprocess.run(['curl', '--fail', '--silent', 'https://127.0.0.1:18443/metadata/timestamp.json'], capture_output=True)
            return result.returncode == 0
        self.wait(ready, 'private signed repository', timeout=30)
        self.run('systemctl', 'restart', 'geoflow-updater')
        self.wait_for_agent()

    def wait_for_agent(self, timeout=30):
        def ready():
            connection = UnixConnection('localhost', timeout=2)
            try:
                connection.request('GET', '/v1/health')
                response = connection.getresponse()
                data = json.loads(response.read())
                require(response.status == 200 and data.get('status') == 'ok' and
                        data.get('version') == self.identity['updater']['version'],
                        'Restarted updater health or candidate version differs')
                return True
            except (ConnectionError, FileNotFoundError, socket.timeout):
                return False
            finally:
                connection.close()
        self.wait(ready, 'restarted updater control API', timeout=timeout)

    def authorize(self):
        text = self.run('geoflow-updater', 'authorization-uri', '--instance', 'primary', log=False)
        for scope, uri in re.findall(r'^(update|backup|rollback): (otpauth://\S+)$', text, re.M):
            self.mask(uri)
            self.factors[scope] = self.mask(urllib.parse.parse_qs(urllib.parse.urlparse(uri).query)['secret'][0])
        require(len(set(self.factors.values())) == 3, 'Expected three distinct authorization factors')
        require((INSTANCE / 'mutation.secret').stat().st_mode & 0o777 == 0o600, 'Master secret permissions changed')

    def legacy(self, same_candidate=False):
        repository = (self.candidate if same_candidate else REPO) / 'tuf/repository'
        baseline = read_json(target(repository, 'releases/current.json'))
        if same_candidate:
            require(baseline == self.manifest and baseline['schema_version'] == 3,
                    'Same-version enrollment must use the exact signed candidate')
        else:
            require(all(baseline.get(key) == value for key, value in LEGACY_BASELINE.items()) and
                    baseline['release_sequence'] < self.manifest['release_sequence'],
                    'Expected the official signed Core baseline ' + LEGACY_BASELINE['version'])
        self.repository(repository)
        if not same_candidate:
            self.source_plan = read_json(target(repository, baseline['upgrade_plan_target']))
        ROOT.mkdir(mode=0o755)
        for relative in ['storage/app/public', 'storage/app/private', 'storage/framework/cache/data',
                         'storage/framework/sessions', 'storage/framework/views', 'storage/logs',
                         'docker-data/prod/postgres', 'docker-data/prod/redis']:
            (ROOT / relative).mkdir(parents=True, exist_ok=True)
        shutil.copyfile(target(repository, baseline['version_target']), ROOT / 'version.json')
        values = {
            'APP_ENV': 'production', 'APP_DEBUG': 'false', 'APP_KEY': 'base64:' + self.mask(base64.b64encode(secrets.token_bytes(32)).decode()),
            'APP_URL': 'http://localhost:18080', 'APP_LOCALE': 'en', 'SESSION_SECURE_COOKIE': 'false',
            'DB_CONNECTION': 'pgsql', 'DB_HOST': 'postgres', 'DB_PORT': '5432', 'DB_DATABASE': 'geo_flow', 'DB_USERNAME': 'geo_user',
            'DB_PASSWORD': self.mask(secrets.token_hex(24)), 'REDIS_HOST': 'redis', 'REDIS_PASSWORD': self.mask(secrets.token_hex(24)),
            'CACHE_STORE': 'redis', 'SESSION_DRIVER': 'database', 'QUEUE_CONNECTION': 'redis', 'BROADCAST_CONNECTION': 'reverb',
            'REVERB_APP_ID': 'rehearsal', 'REVERB_APP_KEY': 'rehearsal', 'REVERB_APP_SECRET': self.mask(secrets.token_hex(24)),
            'REVERB_HOST': 'localhost', 'REVERB_PORT': '18080', 'REVERB_SCHEME': 'http',
            'REVERB_SERVER_PATH': '/reverb', 'REVERB_BROADCAST_HOST': 'reverb',
            'REVERB_BROADCAST_PORT': '18080', 'REVERB_BROADCAST_SCHEME': 'http',
            'GEOFLOW_ADMIN_USERNAME': 'admin', 'GEOFLOW_ADMIN_EMAIL': 'rehearsal@example.invalid',
            'GEOFLOW_ADMIN_PASSWORD': self.mask(secrets.token_hex(24)), 'GEOFLOW_INITIAL_ADMIN_HINT_ENABLED': 'false',
            'GEOFLOW_TELEMETRY_ENABLED': 'false', 'GEOFLOW_UPDATE_CHECK_ENABLED': 'false',
            'GEOFLOW_PRIMARY_HOSTS': 'localhost', 'GEOFLOW_NGINX_PRIMARY_HOST': 'localhost',
            'GEOFLOW_NGINX_PUBLIC_SCHEME': 'http', 'GEOFLOW_NGINX_PUBLIC_PORT': '18080', 'WEB_PORT': '18080',
            'PGVECTOR_IMAGE': 'pgvector/pgvector:pg18', 'REDIS_IMAGE': 'redis:8-alpine',
            'POSTGRES_DATA_DIR': str(ROOT / 'docker-data/prod/postgres'), 'POSTGRES_CONTAINER_DATA_DIR': '/var/lib/postgresql',
            'GEOFLOW_REHEARSAL_MARKER': 'baseline', 'AUTO_OPTIMIZE': 'false',
        }
        (ROOT / '.env.prod').write_text(''.join(f'{key}={value}\n' for key, value in values.items()))
        (ROOT / '.env.prod').chmod(0o640)
        self.run('chown', '-R', '33:33', ROOT / 'storage')
        self.run('chown', '33:33', ROOT / '.env.prod')
        # Initialize the existing PostgreSQL layout before calling the public enrollment command.
        self.run('/usr/bin/docker', 'run', '-d', '--name', 'geoflow-rehearsal-bootstrap-postgres',
                 '-e', 'POSTGRES_DB=geo_flow', '-e', 'POSTGRES_USER=geo_user', '-e', 'POSTGRES_PASSWORD=' + values['DB_PASSWORD'],
                 '-v', str(ROOT / 'docker-data/prod/postgres') + ':/var/lib/postgresql', baseline['postgres_images']['18'])
        def initialized():
            result = subprocess.run(['/usr/bin/docker', 'exec', 'geoflow-rehearsal-bootstrap-postgres', 'sh', '-ec',
                'PGPASSWORD="$POSTGRES_PASSWORD" psql -h 127.0.0.1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Atc "SELECT 1"'], capture_output=True)
            return result.returncode == 0 and result.stdout.strip() == b'1'
        self.wait(initialized, 'initialized existing PostgreSQL database over TCP', 120)
        self.run('/usr/bin/docker', 'stop', 'geoflow-rehearsal-bootstrap-postgres')
        self.run('/usr/bin/docker', 'rm', 'geoflow-rehearsal-bootstrap-postgres')
        if same_candidate:
            self.unmanaged_candidate(baseline)
        self.run('geoflow-updater', 'enroll', '--instance-root', ROOT)
        self.compose('up', '-d', '--wait', 'postgres', 'redis')
        if not same_candidate:
            self.compose('run', '--rm', '--no-deps', '-e', 'GEOFLOW_SECURITY_FRESH_INSTALL_CONFIRMED=true', 'init', 'php', 'artisan', 'migrate', '--force')
            self.compose('run', '--rm', '--no-deps', 'init', 'php', 'artisan', 'geoflow:install', '--no-interaction')
        else:
            require(self.query("SELECT migration || ':' || batch FROM migrations ORDER BY migration;") == self.unmanaged_migrations,
                    'Enrollment changed the initialized migration history')
            self.compose('run', '--rm', '--no-deps', 'init', 'php', 'artisan', 'up')
        self.compose('up', '-d', '--wait', '--wait-timeout', '600')
        self.authorize()
        self.healthy('legacy')
        self.admin_password = values['GEOFLOW_ADMIN_PASSWORD']
        self.login(self.admin_password)
        self.baseline = baseline
        if not same_candidate:
            migrations = {item['name'] for item in self.source_plan['migrations']}
            require(set(self.query('SELECT migration FROM migrations;').splitlines()) == migrations,
                    'Official baseline migrations differ from its signed plan')
            self.record('official-signed-baseline', 'Official signed Core {version} image and sequence {release_sequence} started with '
                        .format(**LEGACY_BASELINE) + f'{len(migrations)} migrations')
        self.record('legacy-enrollment', 'Existing deployment enrolled and started with signed images on PostgreSQL 18 / Redis 8')

    def unmanaged_candidate(self, baseline):
        require(not INSTANCE.exists(), 'Unmanaged fixture already has an updater instance')
        # The signed legacy topology runs the real application before enrollment.
        # Remove its updater bridge so the initial site has no control capability.
        compose = yaml.safe_load(target(self.candidate / 'tuf/repository', baseline['compose_target']).read_text())
        compose = unmanaged_compose(compose, baseline)
        path = ROOT / 'docker-compose.unmanaged.yml'
        path.write_text(yaml.safe_dump(compose, sort_keys=False))
        environment = ROOT / 'unmanaged.env'
        environment.write_text(f'GEOFLOW_INSTANCE_ROOT={ROOT}\nGEOFLOW_POSTGRES_DATA_DIR={ROOT}/docker-data/prod/postgres\n'
                               'GEOFLOW_POSTGRES_CONTAINER_DATA_DIR=/var/lib/postgresql\n')
        command = ['/usr/bin/docker', 'compose', '--env-file', ROOT / '.env.prod', '--env-file', environment, '-f', path]
        self.run(*command, 'up', '-d', '--wait', 'postgres', 'redis')
        self.run(*command, 'run', '--rm', '--no-deps', '-e', 'GEOFLOW_SECURITY_FRESH_INSTALL_CONFIRMED=true',
                 'init', 'php', 'artisan', 'migrate', '--force')
        self.run(*command, 'run', '--rm', '--no-deps', 'init', 'php', 'artisan', 'geoflow:install', '--no-interaction')
        self.run(*command, 'up', '-d', '--no-build', '--wait', '--wait-timeout', '600')
        with urllib.request.urlopen('http://localhost:18080/up', timeout=15) as response:
            require(response.status == 200, 'Unmanaged candidate did not become healthy')
        require(self.query("SELECT count(*) FROM admins WHERE username='admin';") == '1', 'Unmanaged administrator was not initialized')
        require(not INSTANCE.exists(), 'The unmanaged site unexpectedly acquired updater state')
        self.unmanaged_migrations = self.query("SELECT migration || ':' || batch FROM migrations ORDER BY migration;")
        self.save('unmanaged-candidate.json', {'app_image': baseline['app_image'], 'web_image': baseline['web_image'],
            'version': baseline['version'], 'sequence': baseline['release_sequence'],
            'migration_history': self.unmanaged_migrations})
        self.record('unmanaged-candidate-site', 'Signed legacy topology without the updater bridge initialized a healthy real site and administrator before enrollment')
        self.run(*command, 'exec', '-T', 'app', 'php', 'artisan', 'down')
        self.run(*command, 'down', '--timeout', '960')

    def enrollment(self):
        self.current = 'same-sequence-enrollment'
        self.legacy(same_candidate=True)
        enrolled = self.config()
        proof = enrolled.get('enrolled_release_sha256', '')
        sequence = self.manifest['release_sequence']
        require(not enrolled.get('layout') and enrolled['release_sequence'] == sequence and
                enrolled['version'] == self.manifest['version'] and re.fullmatch(r'[a-f0-9]{64}', proof),
                'Enrollment did not persist the candidate identity in the legacy layout')
        self.save('enrollment-identity.json', {'release_sequence': sequence, 'enrolled_release_sha256': proof})
        self.fixture(recoverable=True)

        def conversion_plan(label):
            plan = self.api('GET', 'plan')
            require(plan['strategy'] == 'maintenance' and plan['layout_change'] and
                    plan['source_sequence'] == sequence and plan['target_sequence'] == sequence and
                    not plan['pending_migrations'], 'Expected a same-sequence maintenance layout conversion')
            self.save('plan-' + label + '.json', plan)
            return {'allow_maintenance': True, 'expected_plan_sha256': plan['plan_sha256']}

        def converted(label):
            config = self.config()
            require(config.get('layout') == 'blue-green' and config.get('active_slot') in ['blue', 'green'] and
                    config['release_sequence'] == sequence and config.get('enrolled_release_sha256') == proof,
                    'Conversion lost its same-sequence enrollment identity')
            self.healthy(label)

        payload = conversion_plan('enrollment')
        self.record('same-sequence-enrollment', 'Real enrollment persisted the signed identity and previewed maintenance conversion without changing sequence')
        self.current = 'same-sequence-layout-conversion'
        operation = self.mutate('updates', 'update', payload, 'enrollment-conversion')
        converted('enrollment-conversion')
        checkpoint = operation['recovery_point_id']
        saved = yaml.safe_load((Path('/var/backups/geoflow-updater/primary') / checkpoint / 'managed/instance.yml').read_text())
        require(not saved.get('layout') and saved.get('enrolled_release_sha256') == proof,
                'The recovery point omitted the legacy enrollment identity')
        self.record('same-sequence-layout-conversion', 'Same-version maintenance conversion completed and backed up the legacy layout and enrolled identity')
        rejection = self.api('GET', 'plan', expected=503)
        require(rejection.get('error') == 'plan_failed', 'The already converted same-sequence release was not rejected')
        self.record('enrollment-repeat-rejected', 'A healthy converted deployment rejects another same-sequence conversion preview')
        self.current = 'restored-enrollment-legacy'
        self.corrupt('enrollment-restore', config=True)
        self.mutate('rollbacks', 'rollback', {'recovery_point_id': checkpoint}, 'enrollment-restore')
        self.restored('enrollment-legacy')
        require(not self.config().get('layout') and self.config().get('enrolled_release_sha256') == proof,
                'Full restoration did not restore the legacy enrollment identity')
        self.verify_after_restart()
        rejection = self.api('GET', 'plan', expected=503)
        require(rejection.get('error') == 'plan_failed', 'A held restore allowed another conversion')
        self.record('same-sequence-enrollment-retry-blocked',
                    'Restored enrollment identity persisted across restart and the held instance rejected another conversion')

    def fixture(self, *, recoverable=False):
        self.query('CREATE TABLE IF NOT EXISTS geoflow_rehearsal_markers (id integer PRIMARY KEY, value text NOT NULL);'
                   "INSERT INTO geoflow_rehearsal_markers VALUES (1,'baseline') ON CONFLICT (id) DO UPDATE SET value='baseline';")
        self.redis('SET', 'geoflow:planned-rehearsal:marker', 'baseline')
        (ROOT / 'storage/app/rehearsal.txt').write_text('baseline')
        self.baseline_hashes = {str(path): sha(path) for path in [ROOT / '.env.prod', ROOT / 'version.json',
            INSTANCE / 'instance.yml', INSTANCE / 'release.env', INSTANCE / 'docker-compose.managed.yml']}
        self.migrations = self.query('SELECT migration || \':\' || batch FROM migrations ORDER BY migration;')
        if recoverable:
            self.source_recovery_state = self.recovery_state()
            require(self.source_recovery_state.get('phase') == 'ready', 'Source was not ready before the scenario')
            self.source_admin_version = int(self.query("SELECT auth_version FROM admins WHERE username='admin';"))
            old_cookies = http.cookiejar.CookieJar()
            for cookie in self.cookies:
                old_cookies.set_cookie(copy(cookie))
            self.source_browser = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(old_cookies))
            with self.source_browser.open(PUBLIC_URL + '/geo_admin/dashboard', timeout=30) as response:
                require(response.status == 200 and urllib.parse.urlparse(response.url).path == '/geo_admin/dashboard',
                        'Source administrator session could not read before restoration')
            self.source_token = self.core_token()
            require(self.core_api('GET', 'tasks', token=self.source_token).get('success') is True,
                    'Source token could not read before restoration')
            require(self.redis('ZADD', QUEUE_PROBE_KEY, '4102444800', QUEUE_PROBE_VALUE) == '1',
                    'Delayed queue fixture was not created')
            self.unfinished_work()

    def unfinished_work(self):
        """An active task and a waiting delivery, both too far in the future to run during the rehearsal."""
        def insert(table, **values):
            return int(self.query('INSERT INTO ' + table + ' (' + ', '.join(values) + ') VALUES (' +
                                  ', '.join(values.values()) + ') RETURNING id;').split()[0])
        later = "'2099-01-01 00:00:00'"
        task = insert('tasks', name="'Rehearsal task'", status="'active'", schedule_enabled='1', next_run_at=later,
                      next_publish_at=later, publish_scope="'local_and_distribution'", ai_quality_retrieval_mode="'knowledge_broad'")
        category = insert('categories', name="'Rehearsal'", slug="'rehearsal'")
        author = insert('authors', name="'Rehearsal'")
        channel = insert('distribution_channels', name="'Rehearsal'", domain="'rehearsal.invalid'",
                         endpoint_url="'https://rehearsal.invalid'", status="'active'")
        article = insert('articles', title="'Rehearsal'", slug="'rehearsal'", content="'Rehearsal content.'", category_id=str(category),
                         author_id=str(author), task_id=str(task), status="'published'", review_status="'approved'",
                         publication_intent="'none'", published_at='now()')
        fence = {'origin': 'automatic', 'task_id': task, **{key: int(self.query(f'SELECT {key} FROM {table} WHERE id={row};'))
                 for key, table, row in [('workflow_version', 'articles', article), ('automation_version', 'tasks', task)]}}
        delivery = insert('article_distributions', article_id=str(article), distribution_channel_id=str(channel),
                          idempotency_key="'rehearsal-delivery'", status="'queued'", next_retry_at=later,
                          remote_meta="'" + json.dumps({'workflow_fence': fence}) + "'")
        self.unfinished = {'task': task, 'delivery': delivery}
        self.assert_unfinished_work('active', 'queued')

    def assert_unfinished_work(self, task, delivery):
        require(self.query(f"SELECT status FROM tasks WHERE id={self.unfinished['task']};") == task and
                self.query(f"SELECT status || ':' || attempt_count FROM article_distributions WHERE id={self.unfinished['delivery']};") ==
                delivery + ':0', f'Expected a task that is {task} and a delivery that is {delivery} and was never sent')

    def corrupt(self, label, config=False):
        self.query("UPDATE geoflow_rehearsal_markers SET value='changed' WHERE id=1;")
        self.redis('SET', 'geoflow:planned-rehearsal:marker', 'changed')
        (ROOT / 'storage/app/rehearsal.txt').write_text('changed')
        if config:
            with (ROOT / '.env.prod').open('a') as stream:
                stream.write('\nGEOFLOW_REHEARSAL_AFTER_BACKUP=changed\n')
            with (INSTANCE / 'release.env').open('a') as stream:
                stream.write('\n# rehearsal-after-backup\n')
        self.assert_fixture_values('changed')
        self.record('changed-' + label, 'Verified non-baseline database, Redis and storage markers before restoration')

    def assert_fixture_values(self, value, *, check_redis=True):
        require(self.query('SELECT value FROM geoflow_rehearsal_markers WHERE id=1;') == value,
                'Unexpected database marker, expected ' + value)
        if check_redis:
            require(self.redis('GET', 'geoflow:planned-rehearsal:marker') == value,
                    'Unexpected Redis marker, expected ' + value)
        require((ROOT / 'storage/app/rehearsal.txt').read_text() == value,
                'Unexpected storage marker, expected ' + value)

    def recovery_state(self):
        return read_json(CONTROL / 'public/state.json')

    def assert_background_held(self, state):
        caps = self.api('GET', 'capabilities', protocol=2)
        require(caps.get('updater_protocol') == 5 and caps.get('protocol_version') == 2 and
                caps.get('background_status') == 'held' and caps.get('actions') == ['restore'] and
                caps.get('recovery', {}).get('phase') == 'http_ready' and
                caps['recovery'].get('epoch') == state['epoch'], 'Updater did not expose the held recovery boundary')
        roles = set(self.run('/usr/bin/docker', 'ps', '--format',
                             '{{.Label "com.docker.compose.service"}}', log=False).splitlines())
        require({'app', 'web', 'postgres', 'redis'} <= roles and not roles & BACKGROUND_ROLES,
                'Recovery reopened background services or left HTTP/infrastructure unavailable')
        self.public_health()

    def verify_recovery_hold(self, label):
        state = self.recovery_state()
        authority = read_json(CONTROL / 'authority.json')
        require(state.get('schema_version') == 1 and state.get('minimum_updater_protocol') == 5 and
                state.get('instance_id') == 'primary' and state.get('phase') == 'http_ready' and
                state.get('host_id') == self.source_recovery_state.get('host_id') and
                state.get('epoch') != self.source_recovery_state.get('epoch') and
                re.fullmatch(r'[a-f0-9]{32}', state.get('epoch', '')) and state.get('transaction_id') and
                authority.get('state') == state and authority.get('data_restored') is True and
                authority.get('http_opened') is True, 'Restore did not durably rotate the epoch and open HTTP only')
        manifest = CONTROL / 'quarantine' / state['epoch'] / 'queues.json'
        require(re.fullmatch(r'[a-f0-9]{64}', authority.get('preparation_sha256', '')) and
                sha(manifest) == authority.get('redis_manifest_sha256'), 'Durable restore proofs are missing or inconsistent')
        queue_manifest = read_json(manifest)
        require(queue_manifest.get('status') == 'pass' and queue_manifest.get('epoch') == state['epoch'] and
                queue_manifest.get('entries') and self.redis('EXISTS', QUEUE_PROBE_KEY) == '0' and
                self.redis('ZRANGE', 'geoflow-recovery:' + state['epoch'] + ':payload:' + QUEUE_PROBE_KEY, '0', '-1') == QUEUE_PROBE_VALUE,
                'Restored delayed work was not moved intact to quarantine')
        self.record('protocol-5-redis-quarantined', 'Delayed Redis payload was retained in the new epoch quarantine, outside live queues')
        self.assert_background_held(state)
        self.record('protocol-5-background-held', 'HTTP and infrastructure are healthy; workers, scheduler and Reverb are held')
        require(self.query('SELECT count(*) FROM personal_access_tokens;') == '0' and
                self.query("SELECT auth_version FROM admins WHERE username='admin';") == str(self.source_admin_version + 1),
                'Backup credentials were not invalidated after restore')
        self.core_api('GET', 'tasks', token=self.source_token, expected=401)
        self.assert_session_rejected(self.source_browser, 'A pre-restore administrator session still had access')
        self.record('protocol-5-credentials-invalidated', 'Old administrator session and API token failed after the recovery generation changed')
        self.reset_browser()
        self.login(self.admin_password, read_only=True)
        token = self.core_token()
        require(self.core_api('GET', 'tasks', token=token).get('success') is True,
                'A newly authenticated client could not read tasks')
        count = self.query('SELECT count(*) FROM tasks;')
        rejected = self.core_api('POST', 'tasks', payload={}, token=token, expected=503)
        require(rejected.get('error', {}).get('code') == 'recovery_background_held' and
                self.query('SELECT count(*) FROM tasks;') == count, 'Restored business writes were not held')
        self.record('protocol-5-read-only', 'Fresh administrator and API login read the restored site; a business write was rejected without modifying data')
        self.save('recovery-state-' + label + '.json', state)

    def assert_writable(self, label):
        self.reset_browser()
        self.login(self.admin_password, read_only=True)
        name = 'Rehearsal ' + label
        payload = {'name': name, 'slug': 'rehearsal-' + label}
        token = self.core_token()
        # Core rejects a client that still names the generation from before the recovery.
        stale = self.core_api('POST', 'materials/categories', payload=payload, token=token,
                              epoch=self.source_recovery_state['epoch'], expected=409)
        require(stale.get('error', {}).get('code') == 'recovery_epoch_conflict', 'A client from before the recovery could write')
        created = self.core_api('POST', 'materials/categories', payload=payload, token=token,
                                epoch=self.recovery_state()['epoch'], expected=201)
        require(created.get('success') is True and
                self.query("SELECT count(*) FROM categories WHERE name='" + name + "';") == '1', 'The reopened site did not store a write')

    def assert_background_running(self, label):
        caps = self.api('GET', 'capabilities', protocol=2)
        require(caps.get('background_status') == 'ready' and caps.get('recovery', {}).get('phase') == 'ready',
                'Updater still reports a held recovery')
        roles = set(self.run('/usr/bin/docker', 'ps', '--format',
                             '{{.Label "com.docker.compose.service"}}', log=False).splitlines())
        require({'app', 'web', 'postgres', 'redis', 'queue', 'scheduler', 'reverb'} <= roles, 'Reopening left services stopped')
        self.healthy(label)

    def verify_reopened(self, label, reason, transaction, point):
        """The restored site accepts writes and runs its background work in a new generation."""
        epoch = self.restore_attempts()[-1]['epoch']
        record = read_json(CONTROL / 'reopenings' / (epoch + '.json'))
        state = self.recovery_state()
        authority = read_json(CONTROL / 'authority.json')
        require(state.get('phase') == 'ready' and state.get('transaction_id') is None and authority.get('state') == state and
                state.get('host_id') == self.source_recovery_state['host_id'] and
                state.get('epoch') == record.get('next_epoch') not in [epoch, self.source_recovery_state['epoch']] and
                record.get('reason') == reason and record.get('transaction_id') == transaction and record.get('point_id') == point,
                'Reopening did not commit one new generation for the restored point')
        self.core_api('GET', 'tasks', token=self.source_token, expected=401)
        self.assert_session_rejected(self.source_browser, 'A pre-restore administrator session still had access')
        self.assert_background_running('reopened-' + label)
        self.assert_writable(label)
        self.save('reopening-' + label + '.json', record)

    def verify_unchanged_site_reopened(self, label, transaction, point):
        self.assert_unfinished_work('active', 'queued')
        require(self.redis('ZRANGE', QUEUE_PROBE_KEY, '0', '-1') == QUEUE_PROBE_VALUE, 'Queued work of an unchanged site was not kept')
        self.verify_reopened(label, 'source_unchanged', transaction, point)
        self.record('unchanged-site-reopened', 'Traffic never opened after the recovery point, so the restored site returned to service with its queued work')

    def reopen_confirmed(self, label):
        """The site ran after the recovery point. A host administrator reviews and applies the exact plan."""
        state = self.recovery_state()
        authority = read_json(CONTROL / 'authority.json')
        plan = json.loads(self.run('geoflow-updater', 'reopen', '--dry-run', '--json'))
        actions = {item['name']: item['ids'] for item in plan['actions']}
        require(self.recovery_state() == state and plan['source_unchanged'] is False and
                actions['pause_tasks'] == [self.unfinished['task']] and actions['fail_deliveries'] == [self.unfinished['delivery']],
                'The preview changed the site or did not name the unfinished work')
        self.assert_unfinished_work('active', 'queued')
        rejected = subprocess.run(['geoflow-updater', 'reopen', '--plan-sha256', 'f' * 64], env=self.environment, capture_output=True)
        require(rejected.returncode != 0 and self.recovery_state() == state, 'An unreviewed plan reopened the site')
        self.record('reopen-preview', 'The read-only preview named the unfinished work and another plan was refused')
        self.run('geoflow-updater', 'reopen', '--plan-sha256', plan['plan_sha256'])
        self.verify_reopened(label, 'confirmed', state['transaction_id'], authority['point_id'])
        require(self.redis('EXISTS', QUEUE_PROBE_KEY) == '0', 'Old queued work returned after a confirmed reopening')
        self.run('geoflow-updater', 'reopen', '--plan-sha256', plan['plan_sha256'])
        # At least one complete scheduler minute with every worker running.
        time.sleep(75)
        self.assert_unfinished_work('paused', 'failed')
        self.record('confirmed-reopen', 'The approved plan reopened the site; the old task stayed paused and the old delivery was never sent')

    def upgrade_again(self, label):
        MARKER.unlink(missing_ok=True)
        self.mutate('updates', 'update', self.preview(), 'upgrade-again')
        config = self.config()
        require(config['layout'] == 'blue-green' and config['release_sequence'] == self.manifest['release_sequence'], 'Candidate was not activated')
        self.healthy('upgrade-again')
        self.verify_candidate_services()
        self.record('upgrade-after-recovery', 'The recovered site completed a new upgrade after ' + label)

    def verify_after_restart(self, *, held=True):
        state = self.recovery_state()
        current = self.api('GET', 'operations/current')
        attempts = self.restore_attempts()
        require(current.get('status') == 'succeeded', 'Expected a completed restore before the restart')
        self.run('systemctl', 'restart', 'geoflow-updater')
        self.wait_for_agent()
        require(self.api('GET', 'operations/current') == current and self.recovery_state() == state and
                self.restore_attempts() == attempts,
                'Completed recovery repeated or changed generation after restart')
        if not held:
            self.assert_background_running('after-restart')
            self.record('reopened-after-restart', 'Restart kept the reopened generation, the operation result and running background services')
            return
        self.assert_background_held(state)
        self.record('protocol-5-hold-after-restart', 'Restart preserved the recovery generation, operation result and background hold')

    def restored(self, label, *, held=True):
        self.assert_fixture_values('baseline')
        for path, digest in self.baseline_hashes.items():
            require(sha(path) == digest, 'Restored file differs: ' + path)
        require(self.query('SELECT migration || \':\' || batch FROM migrations ORDER BY migration;') == self.migrations, 'Migration history not restored')
        if held:
            self.verify_recovery_hold(label)
        self.record('restored-' + label, 'Data markers, full configuration hashes and migration history match the baseline')

    def preview(self):
        plan = self.api('GET', 'plan')
        require(plan['strategy'] == 'maintenance' and plan['layout_change'], 'Legacy conversion must require maintenance')
        signed_plan = self.candidate / 'targets-source' / self.manifest['upgrade_plan_target']
        source_migrations = {item['name'] for item in self.source_plan['migrations']}
        expected = [item for item in read_json(signed_plan)['migrations'] if item['name'] not in source_migrations]
        require(plan['source_sequence'] == LEGACY_BASELINE['release_sequence'] and
                plan['target_sequence'] == self.manifest['release_sequence'] and
                plan['target_version'] == self.manifest['version'] and
                plan['upgrade_plan_sha256'] == sha(signed_plan) == self.identity['targets']['upgrade_plan_sha256'] and
                plan['pending_migrations'] == expected,
                'The upgrade plan did not bind the signed target and exact pending migration set')
        return {'allow_maintenance': True, 'expected_plan_sha256': plan['plan_sha256']}

    def verify_legacy_point(self, point, reason):
        require(re.fullmatch(r'[0-9]{8}T[0-9]{6}Z-[a-f0-9]{8}', point or ''), 'Invalid recovery point identity')
        backup = BACKUPS / point
        manifest_path = backup / 'manifest.json'
        manifest = read_json(manifest_path)
        require(manifest['schema_version'] == 1 and manifest['id'] == point and manifest['instance_id'] == 'primary' and
                manifest['root'] == str(ROOT) and manifest['reason'] == reason and
                manifest['release_sequence'] == LEGACY_BASELINE['release_sequence'] and
                manifest['version'] == LEGACY_BASELINE['version'] and not manifest['deployment'].get('layout'),
                'Recovery point did not capture the expected legacy deployment')
        config_files = {'site.env': ROOT / '.env.prod', 'version.json': ROOT / 'version.json',
                        'managed/instance.yml': INSTANCE / 'instance.yml', 'managed/release.env': INSTANCE / 'release.env',
                        'managed/docker-compose.yml': INSTANCE / 'docker-compose.managed.yml'}
        require(set(manifest['files']) == set(config_files) | {'database.dump', 'redis.tar.gz', 'storage.tar.gz'},
                'Recovery point manifest did not cover every backup component')
        for name, entry in manifest['files'].items():
            path = backup / name
            digest = sha(path)
            require(path.stat().st_size == entry['size'] > 0 and digest == entry['sha256'],
                    'Recovery point component checksum or length differs: ' + name)
            if name in config_files:
                require(digest == self.baseline_hashes[str(config_files[name])], 'Backup configuration differs: ' + name)
        self.save('verified-recovery-point.json', {'id': point, 'reason': reason, 'manifest_sha256': sha(manifest_path),
                                                  'components': sorted(manifest['files'])})

    def restore_attempts(self):
        if not RESTORE_ATTEMPTS.exists():
            return []
        return [json.loads(line) for line in RESTORE_ATTEMPTS.read_text().splitlines()]

    def require_recovery_pending(self, operation, identity, point, kind):
        require(operation['id'] == identity and operation['kind'] == kind and
                operation['status'] == 'recovery_required' and operation.get('completed_at') and
                operation.get('recovery_point_id') == point,
                'Interrupted operation lost its recovery hold or point identity: ' + json.dumps(operation))

    def assert_mutations_blocked(self, payload):
        rejected_backup = self.api('POST', 'backups', scope='backup', expected=409)
        rejected_update = self.api('POST', 'updates', payload, 'update', expected=409)
        require(rejected_backup.get('error') == rejected_update.get('error') == 'operation_active',
                'Recovery hold did not reject unrelated mutations')

    def explicit_rollback(self, point, label, *, manual):
        if manual:
            # The web API is restricted to the latest update checkpoint.
            result = json.loads(self.run('geoflow-updater', 'rollback', '--instance', 'primary',
                                         '--recovery-point', point, '--json'))
            self.save('operation-' + label + '.json', result)
            return result
        return self.mutate('rollbacks', 'rollback', {'recovery_point_id': point}, label)

    def install_legacy_scheduler_fixture(self):
        override = self.evidence / 'legacy-scheduler-fixture.yml'
        command = ['php', 'artisan', 'schedule:work']
        override.write_text(yaml.safe_dump({'services': {'scheduler': {'command': command}}}))
        self.compose('-f', override, 'up', '-d', '--no-deps', '--force-recreate', '--wait',
                     '--wait-timeout', '120', 'scheduler')
        actual = self.run('/usr/bin/docker', 'inspect', '--format', '{{json .Config.Cmd}}',
                          self.container('scheduler'))
        require(json.loads(actual) == command, 'Legacy scheduler fixture did not start')
        self.record('legacy-scheduler-fixture', 'Only this rehearsal host uses the legacy scheduler command')

    def exercise_restore_backoff(self, point, update_id, payload):
        RESTORE_FAULT.touch(mode=0o600)
        try:
            started = self.api('POST', 'rollbacks', {'recovery_point_id': point}, 'rollback', expected=202)
            require(started['id'] != update_id, 'Rollback reused the interrupted update identity')
            failed = self.operation(started['id'], ['recovery_required'], 'failed-explicit-rollback')
            self.require_recovery_pending(failed, started['id'], point, 'rollback')
            state = self.recovery_state()
            attempts = self.restore_attempts()
            require(state['phase'] == 'restoring' and state['transaction_id'] == failed['id'] and
                    state['epoch'] != self.source_recovery_state['epoch'] and attempts ==
                    [{'transaction_id': failed['id'], 'epoch': state['epoch'], 'point_id': point, 'blocked': True}],
                    'The injected fault did not block the authorized PostgreSQL restore')

            def backoff(after_attempt):
                current = self.api('GET', 'operations/current')
                self.require_recovery_pending(current, failed['id'], point, 'rollback')
                if current.get('reconcile_attempts', 0) > after_attempt and current.get('next_reconcile_at'):
                    return current
                return None

            before_restart = self.wait(lambda: backoff(0), 'rollback recovery backoff', timeout=45)
            self.assert_mutations_blocked(payload)
        finally:
            RESTORE_FAULT.unlink(missing_ok=True)
        self.run('systemctl', 'restart', 'geoflow-updater')
        self.wait_for_agent()
        restarted = self.api('GET', 'operations/current')
        self.require_recovery_pending(restarted, failed['id'], point, 'rollback')
        require(restarted.get('reconcile_attempts', 0) >= before_restart['reconcile_attempts'] and
                restarted.get('next_reconcile_at', '') >= before_restart['next_reconcile_at'],
                'Rollback backoff did not survive the updater restart')
        after_restart = self.wait(lambda: backoff(restarted['reconcile_attempts']),
                                  'rollback reconciliation after restart', timeout=180)
        require(after_restart['next_reconcile_at'] > restarted['next_reconcile_at'] and
                self.recovery_state() == state and self.restore_attempts() == attempts,
                'Reconciliation changed the recovery generation or attempted PostgreSQL restoration')
        self.save('rollback-backoff.json', {'before_restart': before_restart, 'restarted': restarted,
                                          'after_restart': after_restart,
                                          'attempts': attempts})
        self.record('rollback-backoff-held', 'A failed explicit PostgreSQL restore retained its identity and backoff across restart without replay')
        return failed

    def crash(self, stage, block_restore=False):
        label = 'recovery-backoff' if block_restore else stage
        self.current = 'crash-' + label
        self.fixture(recoverable=True)
        source_authority = read_json(CONTROL / 'authority.json')
        require(source_authority['state'] == self.source_recovery_state, 'Source recovery authority differed from its published state')
        expect_checkpoint = CRASH_STAGES[label]
        manual_point = None
        if not expect_checkpoint:
            backup = self.mutate('backups', 'backup', label='pre-interruption-backup')
            manual_point = backup.get('recovery_point_id')
            require(backup['kind'] == 'backup', 'Fallback point was not made by a manual backup')
            self.verify_legacy_point(manual_point, 'manual-backup')
            self.record('manual-recovery-point', 'Verified a complete independent legacy backup before interrupting the upgrade')
            if stage == 'scheduler-freeze':
                self.install_legacy_scheduler_fixture()
            self.corrupt(label)
        payload = self.preview()
        MARKER.unlink(missing_ok=True)
        FAULT.write_text(json.dumps({'stage': stage, 'after': stage in ['upgrade', 'scheduler-freeze']}))
        FAULT.chmod(0o600)
        operation = self.api('POST', 'updates', payload, 'update', expected=202)
        def boundary():
            if MARKER.exists():
                return True
            current = self.api('GET', 'operations/current')
            require(current['id'] == operation['id'] and not current.get('completed_at'),
                    'Update ended before fault boundary: ' + json.dumps(current))
            return False
        self.wait(boundary, 'durable stage ' + stage)
        transaction = read_json(INSTANCE / 'release-transaction.json')
        expected_stage = 'quiesce' if stage == 'scheduler-freeze' else stage
        require(transaction['stage'] == expected_stage and transaction['operation_id'] == operation['id'], 'Fault hit a different transaction')
        checkpoint = transaction.get('recovery_point_id')
        require(bool(checkpoint) == expect_checkpoint, 'Fault reached the wrong side of the backup checkpoint')
        if stage == 'scheduler-freeze':
            scheduler = self.container('scheduler')
            parent = self.run('/usr/bin/docker', 'inspect', '--format', '{{.State.Pid}}', scheduler)
            processes = self.run('/usr/bin/docker', 'top', scheduler, '-eo', 'pid,stat')
            require(any(parts[0] == parent and parts[1].startswith('T') for line in processes.splitlines()[1:] if len(parts := line.split()) == 2), 'Scheduler spawner was not frozen at interruption')
            self.record('scheduler-frozen-at-interruption', 'The original scheduler PID was stopped when the updater was killed')
        self.save('interrupted-' + label + '.json', {'stage': stage, 'operation_id': operation['id'],
                  'traffic_opened': transaction['traffic_opened'], 'recovery_point_id': checkpoint,
                  'manual_recovery_point_id': manual_point})
        if checkpoint:
            self.verify_legacy_point(checkpoint, 'update-to-' + self.manifest['version'])
            self.record('update-recovery-point', 'Verified the exact complete update checkpoint recorded before the interruption')
            self.corrupt(label)
        self.run('systemctl', 'kill', '--signal=SIGKILL', '--kill-whom=all', 'geoflow-updater')
        FAULT.unlink()
        self.run('systemctl', 'restart', 'geoflow-updater')
        result = self.operation(operation['id'], ['recovery_required'], label)
        self.require_recovery_pending(result, operation['id'], checkpoint, 'update')
        self.assert_mutations_blocked(payload)
        self.require_recovery_pending(self.api('GET', 'operations/current'), operation['id'], checkpoint, 'update')
        journal = read_json(INSTANCE / 'release-transaction.json')
        require(journal['status'] == 'recovery_required' and all(journal.get(key) == transaction.get(key) for key in
                ['operation_id', 'stage', 'traffic_opened', 'recovery_point_id']), 'Updater changed the interrupted release boundary')
        require(self.recovery_state() == self.source_recovery_state and
                read_json(CONTROL / 'authority.json') == source_authority and not self.restore_attempts(),
                'The interrupted upgrade triggered automatic data restoration')
        # The backup-stage interruption leaves Redis stopped after its graceful drain.
        self.assert_fixture_values('changed', check_redis=stage != 'backup')
        self.record('maintenance-interruption-held', 'Restart preserved the update identity and changed data without a restore attempt or epoch rotation and blocked new mutations')
        point = checkpoint or manual_point
        failed = self.exercise_restore_backoff(point, operation['id'], payload) if block_restore else None
        attempts_before_restore = self.restore_attempts()
        restored = self.explicit_rollback(point, 'recover-' + label, manual=not checkpoint)
        require(restored['status'] == 'succeeded' and restored['kind'] == 'rollback' and restored.get('recovery_point_id') == point and
                restored['id'] != operation['id'] and (failed is None or restored['id'] != failed['id']),
                'Restoration did not complete under the explicitly authorized identity')
        # Only the update's own checkpoint and the stopped source containers prove that nothing
        # else ran. The candidate stage follows the removal of the old layout's containers.
        held = not checkpoint or transaction['traffic_opened'] or stage == 'candidate'
        attempts = self.restore_attempts()
        require(attempts[:-1] == attempts_before_restore and
                {**attempts[-1], 'epoch': None} == {'transaction_id': restored['id'], 'epoch': None, 'point_id': point, 'blocked': False},
                'Authorized restoration did not produce exactly one PostgreSQL restore attempt')
        if held:
            authority = read_json(CONTROL / 'authority.json')
            state = self.recovery_state()
            require(state['transaction_id'] == restored['id'] and authority.get('point_id') == point and
                    state['epoch'] == attempts[-1]['epoch'], 'The held generation differs from the authorized restoration')
        self.record('explicit-data-restore', 'A new authorized operation restored the selected point under its own recovery generation')
        self.restored(label, held=held)
        if not held:
            self.verify_unchanged_site_reopened(label, restored['id'], point)
        self.verify_after_restart(held=held)
        if held:
            self.reopen_confirmed(label)
        require(self.restore_attempts() == attempts, 'Completed restoration was replayed after restart')
        self.save('restore-attempts-' + label + '.json', attempts)
        self.record('crash-' + label, 'SIGKILL at the recorded durable stage; correct recovery policy and restart stability')

    def failed_upgrade(self):
        """A failed migration step must restore the site and return it to service without a person."""
        self.current = 'failed-upgrade'
        self.fixture(recoverable=True)
        payload = self.preview()
        MARKER.unlink(missing_ok=True)
        FAULT.write_text(json.dumps({'stage': 'upgrade', 'after': True, 'fail': True}))
        FAULT.chmod(0o600)
        operation = self.api('POST', 'updates', payload, 'update', expected=202)
        result = self.operation(operation['id'], ['rolled_back'], 'failed-upgrade')
        FAULT.unlink()
        point = result.get('recovery_point_id')
        require(MARKER.exists() and self.restore_attempts()[-1]['transaction_id'] == operation['id'] and
                self.restore_attempts()[-1]['point_id'] == point, 'The failed upgrade did not restore its own checkpoint')
        self.verify_legacy_point(point, 'update-to-' + self.manifest['version'])
        self.restored('failed-upgrade', held=False)
        self.verify_unchanged_site_reopened('failed-upgrade', operation['id'], point)
        self.run('systemctl', 'restart', 'geoflow-updater')
        self.wait_for_agent()
        require(self.api('GET', 'operations/current')['status'] == 'rolled_back' and len(self.restore_attempts()) == 1,
                'The completed automatic recovery ran again after restart')
        self.assert_background_running('after-restart')
        self.record('failed-upgrade-recovered', 'A failed upgrade restored its checkpoint and reopened the site without a person')
        self.upgrade_again('an automatic recovery')

    def upgrade(self):
        self.legacy()
        self.repository(self.candidate / 'tuf/repository')
        if self.args.scenario.startswith('crash-'):
            stage = self.args.scenario.removeprefix('crash-')
            if stage == 'recovery-backoff':
                self.crash('upgrade', block_restore=True)
            else:
                self.crash(stage)
            return
        if self.args.scenario == 'failed-upgrade':
            self.failed_upgrade()
            return
        self.current = 'successful-upgrade'
        self.fixture(recoverable=True)
        result = self.mutate('updates', 'update', self.preview(), 'successful-upgrade')
        checkpoint = result['recovery_point_id']
        config = self.config()
        require(config['layout'] == 'blue-green' and config['release_sequence'] == self.manifest['release_sequence'], 'Candidate was not activated')
        self.healthy('candidate')
        self.verify_candidate_services()
        self.assert_session_rejected(self.browser, 'An administrator session from before the upgrade survived it')
        self.reset_browser()
        self.login(self.admin_password, label='after-upgrade')
        target_plan = read_json(self.candidate / 'targets-source' / self.manifest['upgrade_plan_target'])
        require(set(self.query('SELECT migration FROM migrations;').splitlines()) ==
                {item['name'] for item in target_plan['migrations']}, 'Candidate did not apply the complete migration set')
        self.record('signed-upgrade', 'Stable installed deployment converted to the signed candidate with automatic migrations')
        backup = Path('/var/backups/geoflow-updater/primary') / checkpoint
        for name in ['database.dump', 'storage.tar.gz', 'redis.tar.gz', 'site.env', 'version.json', 'managed/instance.yml', 'managed/release.env', 'managed/docker-compose.yml']:
            require((backup / name).is_file(), 'Missing complete backup component: ' + name)
        self.mutate('backups', 'backup', label='manual-backup')
        self.corrupt('manual-rollback', config=True)
        self.mutate('rollbacks', 'rollback', {'recovery_point_id': checkpoint}, 'manual-rollback')
        self.restored('manual-rollback')
        self.verify_after_restart()
        self.record('complete-backup-restore', 'A later manual backup retained the update checkpoint; explicit restore recovered all tested surfaces')
        self.reopen_confirmed('manual-rollback')
        self.upgrade_again('a confirmed reopening')

    def install(self):
        self.repository(self.candidate / 'tuf/repository')
        self.current = 'fresh-install-retry'
        FAULT.write_text(json.dumps({'stage': 'fresh-install', 'after': True}))
        FAULT.chmod(0o600)
        command = ['geoflow-updater', 'install', '--instance', 'primary', '--root', str(ROOT), '--url', 'http://localhost:18080']
        with (self.evidence / 'installation.log').open('w') as output:
            process = subprocess.Popen(command, env=self.environment, stdout=output, stderr=output, start_new_session=True)
            self.wait(lambda: MARKER.exists() or process.poll() is not None, 'fresh installation fault')
            require(MARKER.exists() and process.poll() is None, 'Installation exited before the fault boundary')
            before = {name: sha(ROOT / name) for name in ['.env.prod', 'install-credentials.txt']}
            os.killpg(process.pid, signal.SIGKILL)
            process.wait(timeout=30)
        FAULT.unlink()
        self.run(*command)
        for name, digest in before.items():
            require(sha(ROOT / name) == digest, 'First-install retry replaced ' + name)
        self.run(*command)
        self.authorize()
        self.healthy('fresh-install')
        self.verify_candidate_services()
        credentials = (ROOT / 'install-credentials.txt').read_text()
        password = re.search(r'^Password: (.+)$', credentials, re.M)
        require(password is not None, 'Initial administrator credentials missing')
        self.login(self.mask(password[1]))
        self.record('fresh-install-retry', 'Killed installer after real administrator initialization; repeated install preserved credentials and completed readiness')

    def online(self):
        from planned_online import run_online
        run_online(self, ROOT, INSTANCE, FAULT, MARKER, require, sha)

    def finish(self, success):
        if not self.owns_evidence:
            return
        self.save('result.json', {'schema_version': 1, 'candidate_run_id': str(self.identity['candidate_run_id']),
            'platform': self.args.platform, 'kernel_arch': os.uname().machine, 'mode': self.args.mode, 'scenario': self.args.scenario,
            'harness_commit': os.environ.get('GITHUB_SHA'), 'result': 'pass' if success else 'fail',
            'failed_check': '' if success else self.current, 'checks': self.checks})
        if self.installed:
            self.run('journalctl', '-u', 'geoflow-updater', '--output=cat', '--lines=1000', check=False)
            self.run('/usr/bin/docker', 'ps', '-a', check=False)
            for container in self.run('/usr/bin/docker', 'ps', '-aq', check=False, log=False).splitlines():
                self.run('/usr/bin/docker', 'logs', '--tail', '80', container, check=False)
        # Load generated credentials before redacting captured diagnostics.
        for path in [ROOT / '.env.prod', ROOT / 'install-credentials.txt']:
            if path.exists():
                for line in path.read_text().splitlines():
                    if re.search(r'PASSWORD|SECRET|APP_KEY|Password:', line):
                        self.mask(line.split('=', 1)[-1].removeprefix('Password: ').strip())
        for path in self.evidence.rglob('*'):
            if path.is_file():
                path.write_text(self.redact(path.read_text()))
                path.chmod(0o600)
        uid, gid = int(os.environ['SUDO_UID']), int(os.environ['SUDO_GID'])
        for path in [self.evidence, *self.evidence.rglob('*')]:
            os.chown(path, uid, gid)
        if self.server:
            self.server.terminate()
            self.server.wait(timeout=10)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--candidate', required=True)
    parser.add_argument('--evidence', required=True)
    parser.add_argument('--platform', required=True, choices=['linux-amd64', 'linux-arm64'])
    parser.add_argument('--mode', required=True, choices=MODES)
    parser.add_argument('--scenario', choices=SCENARIOS, help='Run one independently initialized host scenario')
    args = parser.parse_args()
    args.scenario = args.scenario or args.mode
    if args.scenario != args.mode and not (args.mode == 'upgrade' and args.scenario not in MODES):
        parser.error('scenario does not belong to the selected mode')
    rehearsal = Rehearsal(args)
    success = False
    try:
        rehearsal.setup()
        getattr(rehearsal, rehearsal.args.mode)()
        success = True
    except Exception as error:
        if rehearsal.owns_evidence:
            rehearsal.save('failure.txt', traceback.format_exc())
        print('[planned-host] FAIL ' + rehearsal.redact(str(error)), file=sys.stderr, flush=True)
    finally:
        rehearsal.finish(success)
    return 0 if success else 1


if __name__ == '__main__':
    sys.exit(main())
