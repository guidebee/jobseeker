# The search on a cloud computer

`cloud_search.py` connects the search on a cloud computer with the PC where the agents work, through one private storage container.
Read the notes at the top of that file. The settings files, the certificate and all personal data stay outside this repository.

| Setting | Side | Meaning |
|---|---|---|
| `account`, `container` | both | the storage account and its private container |
| `person` | both | the person's data folder |
| `state` | both | a small file that remembers what was sent or fetched |
| `daily_limit` | cloud | most runs that may be asked for in one day |
| `identity` | PC | a JSON file with `tenant_id`, `client_id` and `certificate` |
| `request_file` | PC | where `request` leaves its question for `sync` |
| `schedule` | PC | planned starts, to notice a run whose results never came |
| `live`, `tools` | PC | `live: true` posts the note through `weekly_search.py` in `tools`; otherwise it is only printed |

After a run the cloud's database is the main one: the PC's copy is replaced, so change nothing in it.
When two runs end before the PC looks, only the newest note is read. Nothing is lost: every database holds all earlier jobs.

`../run_search.sh` asks for a run; it reads `settings/cloud-<person>.json` beside it.
