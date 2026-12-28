# Machines and their keys

Every machine has a key of its own, and the server has one too. How they use them is described in compute-agent, in `docs/DEVICE-IDENTITY.md`. This is about running it.

## What the server keeps

- The registered machines, in the database (`databaseDsn`, `DATABASE_DSN`).
- Its own key, in `identityKeyFile` (`IDENTITY_KEY_FILE`), by default `server-identity.key` beside the SMS key, so in `data/`. It is made at the first start, with mode 0600.

The server doesn't start without either. Back up both. Machines know the server by its key: once some are registered, the server refuses to start with another key, or to make a new one. If the key is lost for good, stop the server, delete the rows of the table `devices`, and register every machine again. Whoever has a copy of the key can pose as this server.

## Adding a machine

1. On the dashboard, make a pairing code. It works once, for 10 minutes. Anybody signed in can make one for a machine that only reports; one for full control needs an administrator.
2. On the machine, run `compute-agent pair <server>` and type the code. It shows a check number.
3. On the dashboard, compare the check number and approve the machine, for reporting only or for full control.

| | Sends | Can be sent |
| --- | --- | --- |
| pending | metrics | nothing |
| approved, `reporting` | metrics | the update of its agent |
| approved, `full` | everything | everything |
| revoked | can't connect | |

At most 50 machines can wait for approval after registering with a code. One that isn't approved is forgotten when it wasn't seen for 7 days.

Revoking a machine closes its connection, and it can't come back until it is approved again. Deleting it frees its name too.

## Moving off the shared secret

`authToken` (`AUTH_TOKEN`) is one secret for all machines from before this. The server says in its log at every start when it still accepts it.

1. Update the server and leave `authToken` as it is. Everything goes on as before.
2. Update the agents. Each registers a key by itself, and then waits for approval. It can't be controlled until then.
3. Approve them, comparing the check number that each writes in its log. If it lost the connection just then it doesn't know the number; compare the fingerprint instead. The dashboard lists the machines that still use the shared secret.
4. When none is left, turn the shared secret off on the dashboard. This closes the connections that use it.
5. Remove `authToken` from the server's configuration. Without it the shared secret is never accepted, whatever the dashboard says.

A name that has a key can't connect with the shared secret any more, in any state. To go back to an older agent, delete the machine on the dashboard and put `authToken` back in the agent's configuration.

The agent's names have 1 to 128 letters, digits, dots, dashes and underscores. A machine with another name can't move until its `clientId` is changed; the log says so.

## Behind Traefik or another reverse proxy

Set `trustedProxies` to the networks that the proxy connects from, or `TRUSTED_PROXIES` with commas between them:

```
TRUSTED_PROXIES=172.18.0.0/16
```

The server then takes a client's address from `X-Forwarded-For`, for the audit log and for the limits below: the last address in it that isn't one of these networks. From anybody else the header is ignored, because anybody can send it. So name only the proxy's own network. Without this setting all clients behind the proxy count as one address. The `remote` of a record in the audit log shows which address the server sees.

## Limits

| | An address, a minute | Overall, a minute |
| --- | --- | --- |
| Registrations | 10 | 100 |
| Connections that don't prove who they are | 60 | 600 |

After that the answer is `429` with `Retry-After`. With IPv6 a /64 network counts as one address. An address from which a machine connected in the last 24 hours is spared the overall limit, so that nobody can lock out the others.

## Endpoints

| | Who | |
| --- | --- | --- |
| `POST /api/devices/codes` | signed in; administrators for `full` | makes a pairing code |
| `POST /api/devices/register` | a machine with a code | registers it |
| `GET /api/devices` | administrators | lists the machines, and who uses the shared secret |
| `POST /api/devices/{clientId}/approve` | administrators | approves a machine, or changes its scope |
| `POST /api/devices/{clientId}/revoke` | administrators | |
| `DELETE /api/devices/{clientId}` | administrators | |
| `PUT /api/devices/shared-secret` | administrators | turns the shared secret on or off |
| `GET /ws/agent?auth=key` | machines | connects with a key |

Codes, registrations, approvals, changes of scope, revocations, deletions, moves off the shared secret and the switch are all in the audit log.
