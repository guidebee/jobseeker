"""python -m unittest test_cloud_search   (from this folder; uses no network and no real data)"""
import datetime as dt
import hashlib
import io
import json
import sqlite3
import tempfile
import unittest
import zipfile
from pathlib import Path

import cloud_search as c

RUN = '20270104-080000'
UTC = dt.timezone.utc


class Fake(dict):
    def put(self, name, body): self[name] = body
    def delete(self, name): self.pop(name, None)


def database(path, jobs):
    db = sqlite3.connect(path)
    db.execute('create table if not exists jobs (id integer primary key)')
    db.executemany('insert into jobs values (null)', [()] * jobs)
    db.commit()
    db.close()


class Tests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        root = Path(folder.name)
        self.cloud, self.pc = root / 'cloud', root / 'pc'
        (self.cloud / 'runs').mkdir(parents=True)
        (self.pc / 'runs').mkdir(parents=True)
        self.a = {'person': str(self.cloud), 'state': str(root / 'a' / 'state.json'), 'daily_limit': 2}
        self.b = {'person': str(self.pc), 'state': str(root / 'b' / 'state.json'), 'request_file': str(root / 'b' / 'request.json')}
        self.store, self.told = Fake(), []
        self.tell = lambda code, lines: self.told.append((code, lines))

    def run_in_cloud(self, run=RUN, jobs=5, code=0, digest=True):
        database(self.cloud / 'jobseeker.db', jobs)
        (self.cloud / 'runs' / f'{run}.log').write_text('[jobseeker] Found 3 new recommended job(s).\nSecret title at Company https://x\n', 'utf-8')
        if digest:
            (self.cloud / 'runs' / f'digest-{run}.md').write_text('# digest', 'utf-8')
        c.publish(self.a, self.store, code)

    def jobs(self):
        db = sqlite3.connect(self.pc / 'jobseeker.db')
        try:
            return db.execute('select count(*) from jobs').fetchone()[0]
        finally:
            db.close()

    def test_results_arrive_and_are_told_once(self):
        database(self.pc / 'jobseeker.db', 2)
        self.run_in_cloud()
        c.sync(self.b, self.store, self.tell)
        c.sync(self.b, self.store, self.tell)
        self.assertEqual(self.jobs(), 5)
        self.assertTrue((self.pc / 'runs' / f'digest-{RUN}.md').exists())
        self.assertEqual(len(self.told), 1)
        code, lines = self.told[0]
        self.assertEqual(code, 0)
        self.assertIn(f'log file: runs/{RUN}.log', lines[0])
        self.assertNotIn('Secret title', json.dumps(lines) + self.store['latest.json'].decode())

    def test_only_the_newest_results_stay_in_the_cloud(self):
        self.run_in_cloud()
        self.run_in_cloud('20270107-080000', jobs=1)
        self.assertEqual([x for x in self.store if x.startswith('results/')], ['results/20270107-080000.zip'])

    def test_damaged_results_change_nothing(self):
        database(self.pc / 'jobseeker.db', 2)
        self.run_in_cloud()
        self.store[f'results/{RUN}.zip'] += b'x'
        c.sync(self.b, self.store, self.tell)
        self.assertEqual((self.jobs(), self.told[0][0]), (2, 4))

    def test_a_file_that_is_no_job_database_is_told_once_and_leaves_nothing(self):
        database(self.pc / 'jobseeker.db', 2)
        empty = self.cloud / 'empty.db'
        sqlite3.connect(empty).close()
        for number, content in enumerate((b'not a database, but long enough to be read as one' * 40, empty.read_bytes(), None)):
            self.told.clear()
            self.run_in_cloud()
            if content is None:
                pack = b'not a zip file'
            else:
                box = io.BytesIO()
                with zipfile.ZipFile(box, 'w') as out:
                    out.writestr('jobseeker.db', content)
                    out.writestr(f'runs/{RUN}.log', 'new')
                pack = box.getvalue()
            note = {**json.loads(self.store['latest.json']), 'run': RUN, 'id': str(number), 'sha256': hashlib.sha256(pack).hexdigest()}
            self.store.update({f'results/{RUN}.zip': pack, 'latest.json': json.dumps(note).encode()})
            c.sync(self.b, self.store, self.tell)
            c.sync(self.b, self.store, self.tell)
            self.assertEqual([code for code, _ in self.told], [4])
            self.assertEqual(self.jobs(), 2)
            self.assertEqual(sorted(p.name for p in self.pc.rglob('*')), ['jobseeker.db', 'runs'])

    def test_the_text_of_an_error_stays_in_the_log(self):
        database(self.cloud / 'jobseeker.db', 1)
        (self.cloud / 'runs' / f'{RUN}.log').write_text('[jobseeker] ERROR: Secret title https://x\n', 'utf-8')
        c.publish(self.a, self.store, 1)
        self.assertNotIn('Secret', self.store['latest.json'].decode())
        self.assertIn('ERROR: the reason is in the log', self.store['latest.json'].decode())

    def test_the_run_command_finds_its_files(self):
        tools = Path(c.__file__).resolve().parent.parent
        text = (tools / 'run_search.sh').read_text('utf-8')
        self.assertIn('"$HERE/cloud/cloud_search.py" "$HERE/settings/cloud-$1.json" request', text)
        self.assertTrue((tools / 'cloud' / 'cloud_search.py').exists())

    def test_a_missed_run_is_told_when_the_pc_was_off_that_day(self):
        self.b['schedule'] = [{'weekday': 0, 'from': '2027-01-04'}]
        for day in (3, 6, 7):
            c.sync(self.b, self.store, self.tell, dt.datetime(2027, 1, day, 9, tzinfo=UTC))
        self.assertEqual([code for code, _ in self.told], [4])

    def test_a_smaller_database_is_refused(self):
        database(self.pc / 'jobseeker.db', 9)
        self.run_in_cloud()
        c.sync(self.b, self.store, self.tell)
        self.assertEqual((self.jobs(), self.told[0][0]), (9, 4))
        self.assertFalse((self.pc / 'jobseeker.db.new').exists())

    def test_a_failed_or_stopped_run_is_told_as_failed(self):
        self.run_in_cloud(code=1)
        c.sync(self.b, self.store, self.tell)
        c.publish(self.a, self.store, None)           # stopped before it wrote a log
        c.sync(self.b, self.store, self.tell)
        self.assertEqual([code for code, _ in self.told], [1, None])

    def test_no_new_log_never_counts_as_a_finished_run(self):
        self.run_in_cloud()
        c.sync(self.b, self.store, self.tell)
        c.publish(self.a, self.store, 0)
        c.sync(self.b, self.store, self.tell)
        self.assertEqual([code for code, _ in self.told], [0, 4])

    def test_a_request_starts_one_run_and_two_a_day_at_most(self):
        started = []
        go = lambda: started.append(1) or True
        for _ in range(3):
            c.request(self.b)
            self.assertIn('already asked', c.request(self.b))
            c.sync(self.b, self.store, self.tell)
            c.poll(self.a, self.store, go)
            self.assertEqual(c.poll(self.a, self.store, go), 'nothing asked')
        self.assertEqual(len(started), 2)

    def test_an_old_request_and_an_active_run_start_nothing(self):
        self.store['request.json'] = json.dumps({'at': '2027-01-04T00:00:00+00:00'}).encode()
        self.assertIn('too old', c.poll(self.a, self.store, self.fail, dt.datetime(2027, 1, 4, 7, tzinfo=UTC)))
        self.store['request.json'] = json.dumps({'at': '2027-01-04T00:00:00+00:00'}).encode()
        self.assertIn('already active', c.poll(self.a, self.store, lambda: False, dt.datetime(2027, 1, 4, 1, tzinfo=UTC)))

    def test_missing_results_are_told_once(self):
        zone = dt.timezone(dt.timedelta(hours=11))
        self.b['schedule'] = [{'weekday': 0, 'from': '2027-01-04'}]
        for day, hour in ((28, 14), (4, 12), (4, 14), (4, 15), (5, 9)):
            month, year = (12, 2026) if day == 28 else (1, 2027)
            c.sync(self.b, self.store, self.tell, dt.datetime(year, month, day, hour, tzinfo=zone))
        self.assertEqual([code for code, _ in self.told], [4])


if __name__ == '__main__':
    unittest.main()
