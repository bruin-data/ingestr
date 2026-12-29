# Apache Iggy

Read a topic from [Apache Iggy](https://iggy.apache.org/) over TCP. This connector uses the Iggy 0.10 Go SDK and was tested with server 0.10.0.

```sh
ingestr ingest \
  --source-uri 'iggy://iggy:iggy@localhost:8090?stream=shop' \
  --source-table orders \
  --dest-uri duckdb:///iggy.duckdb \
  --dest-table dest.orders
```

Set `stream` to the stream name and `--source-table` to the topic name. URL-encode special characters in credentials.

The connection is unencrypted by default. Add `&tls=true` to use TLS. Set `tls_ca_file` to the path of a CA certificate if the system does not trust the server certificate, and `tls_domain` if the certificate names a different host.

## Batch

At the start of a read, ingestr records the last offset in every partition. It reads retained messages through those offsets without changing consumer offsets. The default strategy is replace. Use `--interval-start` and `--interval-end` to filter by the time the broker received each message. Both bounds are inclusive. Filtering happens on the client.

| Column | Type | Contents |
| --- | --- | --- |
| `iggy_msg_id` | string | Stable identity built from stream, topic, partition, partition incarnation and offset |
| `data` | JSON | Original JSON value, a JSON string for other UTF-8 text, or a base64 string for invalid UTF-8 |
| `iggy` | JSON | Stream, topic, partition, offset, original message ID in hex, server and origin timestamps in microseconds, raw user headers in base64 and payload encoding (`json`, `text` or `base64`) |

## Streaming

Add `--stream` to consume continuously. Set `&group_id=warehouse` in the source URI to override the default group `ingestr`. The user needs permission to join the group and create it if missing. Use separate groups for independent destinations.

Streaming resumes from group offsets and ignores interval filters. The ID column is named `msg_id` and is the default merge key. Use a separate destination table from batch runs. Offsets are stored after a successful destination flush. A crash can replay messages, so use merge to avoid duplicates. After a forced shutdown the broker may keep the old member until its session expires. Allow time for reassignment, especially after a broker restart.
