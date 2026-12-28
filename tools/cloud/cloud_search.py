"""cloud_search.py: the weekly search runs on a cloud computer; its results come back to the PC where the agents work.

The two sides never talk to each other. They share one private storage container:
    request.json          PC -> cloud: "please run now"
    results/<run>.zip     cloud -> PC: the database, the run's log and its digest
    latest.json           cloud -> PC: which run is the newest, its exit code, its receipt and the zip's SHA-256

    python cloud_search.py SETTINGS publish    cloud, after every run (also a failed one): put the results in the container
    python cloud_search.py SETTINGS poll       cloud, every few minutes: start a run if one was asked for
    python cloud_search.py SETTINGS request    PC: ask for a run (leaves a file; `sync` sends it, so the caller needs no cloud access)
    python cloud_search.py SETTINGS sync       PC, every few minutes: send a waiting request, fetch new results, tell the project manager

SETTINGS is a JSON file kept outside the repository. See README.md in this folder.
"""
import datetime as dt
import hashlib
import io
import json
import os
import re
import sqlite3
import ssl
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
import zipfile
from pathlib import Path

VERSION = '2021-08-06'
RUN = re.compile(r'\d{8}-\d{6}')
RECEIPT = ('[run_weekly]', '[jobseeker]')


class Problem(Exception):
    pass


# -- storage -----------------------------------------------------------------------------------------------------------------------------

class Storage:
    """get, put and delete in one container, signed in as the cloud computer itself or, on the PC, with a certificate."""

    def __init__(self, settings):
        self.base = f"https://{settings['account']}.blob.core.windows.net/{settings['container']}/"
        self.identity, self.token = settings.get('identity'), None
        self.context = ssl.create_default_context()
        self.context.verify_flags &= ~ssl.VERIFY_X509_STRICT      # an antivirus may re-sign HTTPS with a root that strict mode refuses

    def _open(self, request, timeout=120):
        with urllib.request.urlopen(request, timeout=timeout, context=self.context) as reply:
            return reply.read()

    def bearer(self):
        if self.token:
            return self.token
        if self.identity:
            import jwt
            from cryptography import x509
            from cryptography.hazmat.primitives import hashes
            import base64
            known = json.loads(Path(self.identity).read_text('utf-8'))
            pem = Path(known['certificate']).read_bytes()
            thumb = base64.urlsafe_b64encode(x509.load_pem_x509_certificate(pem).fingerprint(hashes.SHA256())).rstrip(b'=').decode()
            url, now = f"https://login.microsoftonline.com/{known['tenant_id']}/oauth2/v2.0/token", int(time.time())
            claim = {'aud': url, 'iss': known['client_id'], 'sub': known['client_id'], 'jti': str(uuid.uuid4()), 'nbf': now, 'exp': now + 300}
            form = {'client_id': known['client_id'], 'grant_type': 'client_credentials', 'scope': 'https://storage.azure.com/.default',
                    'client_assertion_type': 'urn:ietf:params:oauth:client-assertion-type:jwt-bearer',
                    'client_assertion': jwt.encode(claim, pem, algorithm='PS256', headers={'x5t#S256': thumb})}
            request = urllib.request.Request(url, urllib.parse.urlencode(form).encode())
        else:
            request = urllib.request.Request('http://169.254.169.254/metadata/identity/oauth2/token?api-version=2018-02-01'
                                             '&resource=https://storage.azure.com/', headers={'Metadata': 'true'})
        self.token = json.loads(self._open(request, 30))['access_token']
        return self.token

    def call(self, method, name, body=None, **extra):
        headers = {'Authorization': 'Bearer ' + self.bearer(), 'x-ms-version': VERSION, **extra}
        return self._open(urllib.request.Request(self.base + name, data=body, method=method, headers=headers))

    def get(self, name):
        """The content, or None when there is no such file."""
        try:
            return self.call('GET', name)
        except urllib.error.HTTPError as error:
            if error.code == 404:
                return None
            raise

    def put(self, name, body):
        self.call('PUT', name, body, **{'x-ms-blob-type': 'BlockBlob', 'Content-Type': 'application/octet-stream'})

    def delete(self, name):
        try:
            self.call('DELETE', name)
        except urllib.error.HTTPError as error:
            if error.code != 404:
                raise


def load(path, default):
    try:
        return json.loads(Path(path).read_text('utf-8'))
    except FileNotFoundError:
        return default


def save(path, value):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    new = path.with_name(path.name + '.new')
    new.write_text(json.dumps(value, indent=1), 'utf-8')
    os.replace(new, path)


# -- the cloud side ----------------------------------------------------------------------------------------------------------------------

def publish(settings, storage, code):
    """After a run. `code` is run_weekly.sh's exit code, or None when the run was stopped or never got that far."""
    person = Path(settings['person'])
    state = load(settings['state'], {})
    logs = sorted(p.stem for p in (person / 'runs').glob('*.log') if RUN.fullmatch(p.stem))
    run = logs[-1] if logs and logs[-1] != state.get('published') else None
    note = {'run': run, 'code': code, 'finished': dt.datetime.now(dt.timezone.utc).isoformat(timespec='seconds'), 'receipt': [], 'id': uuid.uuid4().hex}
    if run:
        log = (person / 'runs' / f'{run}.log').read_text('utf-8', 'replace')
        wanted = re.compile(r'\[jobseeker\] (Found|No new|Digest written|Marking|Step)')      # counts and step names, never a title or link
        lines = ['[jobseeker] ERROR: the reason is in the log' if x.startswith('[jobseeker] ERROR') else x      # its text could quote anything
                 for x in log.splitlines() if wanted.match(x) or x.startswith('[jobseeker] ERROR')]
        note['receipt'] = [f'[run_weekly] log file: runs/{run}.log (in the person folder)'] + lines[-20:]
        pack = io.BytesIO()
        with tempfile.TemporaryDirectory() as folder, zipfile.ZipFile(pack, 'w', zipfile.ZIP_DEFLATED) as out:
            copy = Path(folder, 'jobseeker.db')
            source, target = sqlite3.connect(person / 'jobseeker.db'), sqlite3.connect(copy)
            source.backup(target)
            source.close(), target.close()
            out.write(copy, 'jobseeker.db')
            for name in (f'{run}.log', f'digest-{run}.md'):
                if (person / 'runs' / name).exists():
                    out.write(person / 'runs' / name, 'runs/' + name)
        note['sha256'] = hashlib.sha256(pack.getvalue()).hexdigest()
        storage.put(f'results/{run}.zip', pack.getvalue())
    storage.put('latest.json', json.dumps(note).encode())
    if run:
        if state.get('published'):
            storage.delete(f"results/{state['published']}.zip")
        save(settings['state'], {**state, 'published': run})
    print(f"published run {run}, exit code {code}")


def poll(settings, storage, start, now=None):
    """Starts a run when the PC asked for one: at most `daily_limit` a day, never two at once, and never for an old request."""
    raw = storage.get('request.json')
    if raw is None:
        return 'nothing asked'
    storage.delete('request.json')      # first, so that one request can never start two runs
    now = now or dt.datetime.now(dt.timezone.utc)
    asked = dt.datetime.fromisoformat(json.loads(raw)['at'])
    if not dt.timedelta(minutes=-5) < now - asked < dt.timedelta(hours=6):
        return 'the request was too old'
    path = Path(settings['state']).with_name('requests.json')
    today = now.date().isoformat()
    started = [x for x in load(path, []) if x == today]
    if len(started) >= settings.get('daily_limit', 2):
        return 'the daily limit is reached'
    if not start():
        return 'a run is already active'
    save(path, started + [today])
    return 'started'


def start_unit():
    state = subprocess.run(['systemctl', 'is-active', 'jobseeker.service'], capture_output=True, text=True).stdout.strip()
    if state in ('active', 'activating', 'deactivating'):
        return False
    subprocess.run(['systemctl', 'start', '--no-block', 'jobseeker.service'], check=True)
    return True


# -- the PC side -------------------------------------------------------------------------------------------------------------------------

def request(settings):
    path = Path(settings['request_file'])
    if path.exists():
        return 'A run was already asked for and will be sent within a few minutes. Nothing was added.'
    save(path, {'at': dt.datetime.now(dt.timezone.utc).isoformat(timespec='seconds')})
    return ('Asked the cloud computer for a run. It starts within about ten minutes, unless one is already active or two were asked for today.\n'
            'A run takes one to two hours. Do not wait for it: the project manager posts the next task when the results are here.')


def replace(new, old, tries=20):
    """os.replace, waiting for a reader of the old file to finish (Windows refuses to replace an open file)."""
    for left in range(tries, 0, -1):
        try:
            return os.replace(new, old)
        except PermissionError:
            if left == 1:
                raise
            time.sleep(3)


def look(path):
    """(integrity_check's answer, number of jobs) of a database; a Problem when it cannot be read as one."""
    db = sqlite3.connect(f"file:{path.as_posix()}?mode=ro", uri=True)
    try:
        return db.execute('pragma integrity_check').fetchone()[0], db.execute('select count(*) from jobs').fetchone()[0]
    except sqlite3.Error as error:
        raise Problem(f'{path.name} cannot be read as the job database ({type(error).__name__})') from None
    finally:
        db.close()


def install(settings, storage, note):
    """Checks the results completely before the first file is replaced. The database never uses WAL mode, so it is one file."""
    run, person = note['run'], Path(settings['person'])
    if not RUN.fullmatch(run):
        raise Problem('the run has an unexpected name')
    pack = storage.get(f'results/{run}.zip')
    if pack is None or hashlib.sha256(pack).hexdigest() != note['sha256']:
        raise Problem('the results are missing or damaged')
    (person / 'runs').mkdir(parents=True, exist_ok=True)
    allowed = {'jobseeker.db', f'runs/{run}.log', f'runs/digest-{run}.md'}
    new, mine = person / 'jobseeker.db.new', person / 'jobseeker.db'
    try:
        with zipfile.ZipFile(io.BytesIO(pack)) as box:
            files = {name: box.read(name) for name in box.namelist() if name in allowed}
            if not {'jobseeker.db', f'runs/{run}.log'} <= set(box.namelist()) <= allowed:
                raise Problem('the results hold unexpected files')
        new.write_bytes(files.pop('jobseeker.db'))
        (fine, count), have = look(new), look(mine)[1] if mine.exists() else 0
        if fine != 'ok' or count < have:      # jobs are never removed, so fewer jobs means a wrong or empty database
            raise Problem(f'the new database was refused ({count} jobs, {have} here)')
        replace(new, mine)
        for name, content in files.items():
            (person / name).write_bytes(content)
    except zipfile.BadZipFile:
        raise Problem('the results are not a zip file') from None
    finally:
        new.unlink(missing_ok=True)
    return count


def missed(schedule, last, now):
    """The start time of the last planned run whose results should be here by now, or None; also when the PC was off that day.
    `schedule`: [{"weekday": 0, "from": "2027-01-04"}]"""
    for plan in schedule:
        start = now.replace(hour=plan.get('hour', 8), minute=0, second=0, microsecond=0) - dt.timedelta(days=(now.weekday() - plan['weekday']) % 7)
        if start.date().isoformat() >= plan['from'] and now > start + dt.timedelta(hours=5):
            if not last or dt.datetime.fromisoformat(last).astimezone(start.tzinfo) < start:
                return start.isoformat()
    return None


def sync(settings, storage, tell, now=None):
    """`tell(code, receipt lines)` posts the note for the project manager."""
    now, done = now or dt.datetime.now().astimezone(), []
    waiting, state = Path(settings['request_file']), load(settings['state'], {})
    if waiting.exists():
        storage.put('request.json', waiting.read_bytes())
        waiting.unlink()
        done.append('request sent')
    raw = storage.get('latest.json')
    note = json.loads(raw) if raw else None
    if note and note['id'] != state.get('id'):
        lines = [x for x in note['receipt'] if x.startswith(RECEIPT)]
        code = note['code']
        if note['run']:
            try:
                done.append(f"run {note['run']}: {install(settings, storage, note)} jobs")
            except Problem as error:
                code, lines = 4, lines + [f'[run_weekly] ERROR: {error}']
                done.append(str(error))
        elif code == 0:
            code = 4
        # Remembered before the note is posted: a second note for one run would start the agents twice.
        state = {**state, 'id': note['id'], 'finished': note['finished']}
        save(settings['state'], state)
        tell(code, lines)
    late = missed(settings.get('schedule', []), state.get('finished'), now)
    if late and late != state.get('late'):
        save(settings['state'], {**state, 'late': late})
        tell(4, ['[run_weekly] ERROR: no results came from the cloud computer within five hours of the planned start'])
        done.append('late')
    return done


def teller(settings):
    def tell(code, lines):
        if not settings.get('live'):
            print('TEST, not posted: exit code', code, *lines, sep='\n  ')
            return
        sys.path.insert(0, settings['tools'])
        import weekly_search
        weekly_search.post(*weekly_search.note(code, lines))
    return tell


def main():
    if len(sys.argv) < 3 or sys.argv[2] not in ('publish', 'poll', 'request', 'sync'):
        sys.exit(__doc__)
    settings, action = json.loads(Path(sys.argv[1]).read_text('utf-8')), sys.argv[2]
    if action == 'request':
        print(request(settings))
    elif action == 'publish':
        status = os.environ.get('EXIT_STATUS', '')
        publish(settings, Storage(settings), int(status) if os.environ.get('EXIT_CODE') == 'exited' and status.isdigit() else None)
    elif action == 'poll':
        print(poll(settings, Storage(settings), start_unit))
    else:
        for line in sync(settings, Storage(settings), teller(settings)):
            print(dt.datetime.now().strftime('%Y-%m-%d %H:%M:%S'), line)


if __name__ == '__main__':
    main()
