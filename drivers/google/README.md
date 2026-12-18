# Google Compute Engine driver

This driver provisions and destroys Compute Engine instances for the autoscaler. This document describes how it handles slow, failed and rate-limited calls, and the settings that shape it.

## Configuration

Setting `DRONE_GOOGLE_PROJECT` selects this driver.

| Variable | Default | Purpose |
|---|---|---|
| `DRONE_GOOGLE_PROJECT` | | Project to create instances in. Required. |
| `DRONE_GOOGLE_ZONE` | `us-central1-a` | Zones to create instances in, comma-separated. Each instance is created in a zone picked at random. |
| `DRONE_GOOGLE_MACHINE_TYPE` | `n1-standard-1` | Machine type. |
| `DRONE_GOOGLE_MACHINE_IMAGE` | `ubuntu-os-cloud/global/images/ubuntu-2004-focal-v20220712` | Boot image, as `project/global/images/name`. |
| `DRONE_GOOGLE_DISK_SIZE` | `50` | Boot disk size in GB. |
| `DRONE_GOOGLE_DISK_TYPE` | `pd-standard` | Boot disk type. |
| `DRONE_GOOGLE_NETWORK` | `global/networks/default` | Network to attach instances to. |
| `DRONE_GOOGLE_SUBNETWORK` | | Subnetwork to attach instances to. |
| `DRONE_GOOGLE_STACK_TYPE` | `IPV4_ONLY` | IP stack type. `IPV4_IPV6` also requests an external IPv6 address. |
| `DRONE_GOOGLE_PRIVATE_IP` | `false` | When true, instances get no external IPv4 address and the autoscaler connects over the private address. |
| `DRONE_GOOGLE_TAGS` | `allow-docker` | Network tags, comma-separated. With the default tags, the driver creates a `default-allow-docker` firewall rule (tcp 2376) on first use if one does not exist. |
| `DRONE_GOOGLE_LABELS` | | Labels to apply, as comma-separated `key:value` pairs. |
| `DRONE_GOOGLE_SCOPES` | see description | OAuth scopes for the instance's service account, comma-separated. Defaults to `devstorage.read_only`, `logging.write`, `monitoring.write` and `trace.append`, each under `https://www.googleapis.com/auth/`. |
| `DRONE_GOOGLE_SERVICE_ACCOUNT_EMAIL` | `default` | Service account to attach to instances. |
| `DRONE_GOOGLE_USERDATA` | | Cloud-init template, inline. |
| `DRONE_GOOGLE_USERDATA_FILE` | | Path to a cloud-init template. Takes precedence over `DRONE_GOOGLE_USERDATA` if both are set, and must be readable at startup. |
| `DRONE_GOOGLE_USERDATA_KEY` | `user-data` | Metadata key the template is stored under, so it can be set to a startup script instead. |
| `DRONE_GOOGLE_READ_RATELIMIT` | `25` | Requests per second for operation-status reads. |
| `DRONE_GOOGLE_SERVER_CREATE_TIMEOUT` | unset (no limit of its own) | Longest a `Create` call may take. Optional; see [Timeouts](#timeouts) before setting it. |

The destroy timeout and retry timings below are provider defaults and are not exposed as environment variables.

## Operations

An insert or delete is only treated as finished once Compute Engine reports the operation `DONE`. A failed operation can report its error while it is still running, and a failed insert keeps its instance name reserved until the operation finishes, so acting on the error early could re-insert the same name and hit a conflict. Inserts carry a request ID so a retried insert is idempotent.

An operation that reaches `DONE` with an error is definitive: nothing was created.

Transient errors (408, 500, 502, 503, 504) are retried with a capped exponential backoff. A rate limit, either a 429 or a 403 with reason `rateLimitExceeded`, is retried after the server's `Retry-After` (10 seconds if it sends none).

## Shared rate-limit coordination

One provider serves every concurrent `Create` and `Destroy`, and a rate limit applies to the whole project's quota in a region, not to one call. So the provider keeps shared state, so that calls do not each rediscover the same limit:

- A rate-limit response to an insert or a delete records a backoff window for that zone's region that honors the server's `Retry-After`, clamped to between 1 second and 1 minute. Compute's write quota is per project per region, so a limit in one region does not pause or queue `Create` calls in another. Zones of the same region share one window and one turn.
- A rate limit while polling an operation is a read-quota hit. That call waits it out itself, but it does not pause other calls' inserts.
- While a window is active, `Create` calls queue for a turn, roughly in order, and only one inserts at a time. The turn is released as soon as the insert request returns, so it is not held while the operation is polled. Queueing continues after the window expires, until the call holding the turn finishes its insert with nobody waiting behind it. Only then do inserts run concurrently again, so a call arriving just after the window expires doesn't insert beside the recovery insert.
- A call won't wait for a turn into its deadline. If the create timeout is set and the wait would leave less than a sixth of it, the call gives up with a "rate limited" error instead of starting an attempt it can't finish.
- A call does not start a wait that would outlast its caller's deadline (or leave too little time for the attempt that follows). It gives up with a clear "rate limited" error instead of timing out opaquely. Otherwise, waiting is bounded only by that deadline, which is the engine's one hour unless a create timeout is set per attempt.
- A rate-limited poll is retried until the caller's deadline, waiting at least 1 second each time. Giving up earlier on an accepted insert could leave a running instance behind. Five consecutive insert rate limits that arrive without a wait in between make `Create` give up.
- `Destroy` publishes its rate-limit hits into its region's window but is never paced by it.

## Timeouts

- **Create** (`DRONE_GOOGLE_SERVER_CREATE_TIMEOUT`): when set, bounds one attempt, from the insert through its operation poll and the follow-up read. Time spent waiting for a rate-limit turn is not part of the attempt. It is unset by default, so `Create` adds no deadline of its own and is bounded only by the deadline the autoscaler engine already gives it (one hour). A value of zero or less also means no limit.
- **Destroy**: bounded to 15 minutes, covering both the delete request and waiting for the delete operation.

Setting a create timeout is only recommended when the reaper is enabled (`DRONE_REAPER_ENABLED`) and/or another automated process cleans up stray instances. A timeout that fires after Google accepted the insert leaves an instance that may still come up. That includes an attempt whose operation polls stay rate limited until the timeout. The reaper (see below) is what destroys it. Without the reaper or some other cleanup, that VM keeps running untracked. Also choose a value above what a slow-but-successful creation takes, because a value that is too low turns working creations into failures. The timeout also covers the one-time default firewall rule setup that the first `Create` performs.

## Unconfirmed inserts

Once Google may have accepted an insert, the instance may exist even if `Create` cannot confirm it. This happens when:
- the insert gets no definitive answer from Google: the request times out or is cancelled, fails at the network level, or keeps returning a transient status (408, 500, 502, 503, 504) through every retry;
- the deadline passes while polling the operation, including while it is rate limited;
- the follow-up read fails or times out.

A definitive answer from Google, such as a stockout, quota error, rate limit or conflict, is not in this group: nothing was created. An insert that was never sent, because the context had already expired, is also not in this group. In the cases above `Create`:

- does **not** retry the insert, since the same name would only conflict;
- does **not** delete anything itself;
- returns the instance's identity (ID and zone) together with an error.

The engine records the server as errored along with its ID, and the reaper (`DRONE_REAPER_ENABLED`, off by default) then destroys it. If nothing was created, the delete returns not-found and is treated as already done. Without this, an errored server has no ID, so the reaper removes its database row and leaves the running VM behind.

## Destroy

`Destroy` retries transient errors and treats a not-found response as success. Any other failure, including a timeout while waiting on the operation, leaves the server in the errored state for the reaper to retry. A retry after a delete that actually succeeded returns not-found and is treated as done.

## Logging

- A slow response, where a deadline (the create timeout, if set) elapsed before the insert finished, logs at Warn.
- A failed insert operation, a failed read-back, and a failed delete operation log at Error.
- A delete that was accepted but could not be confirmed logs at Warn.
- Waiting for a rate-limit turn, and giving up on one, log at Info.
