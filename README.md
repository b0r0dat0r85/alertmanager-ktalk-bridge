# KTalk Alertmanager Bridge

Small Go service that receives Prometheus Alertmanager webhooks and forwards them to KTalk.

## Features

- Receives Alertmanager webhook payloads over HTTP
- Optional Bearer token check for inbound requests
- Renders outbound KTalk message using Go templates
- Sends JSON payload to KTalk webhook URL
- Uses a JSON configuration file
- No third-party Go dependencies

## Files

- `main.go` - application source code
- `go.mod` - Go module file
- `config.json.example` - example configuration

## Requirements

- Go 1.22 or newer

## Compile

```bash
go build -o ktalk-alertmanager-bridge .
```

## Prepare config

```bash
cp config.json.example config.json
nano config.json
```

Required fields to change:

- `ktalk.webhook_url`
- `ktalk.room_id`
- `ktalk.message_template` if you want custom formatting
- `server.inbound_bearer_token` if you want Alertmanager to authenticate

## Run

```bash
./ktalk-alertmanager-bridge -config config.json
```

The service listens on `:8080` by default and exposes:

- webhook endpoint: `/alertmanager`
- health endpoint: `/healthz`

## Example Alertmanager config

```yaml
route:
  receiver: ktalk-bridge
  group_by: ["alertname", "cluster"]
  group_wait: 30s
  group_interval: 5m
  repeat_interval: 4h

receivers:
  - name: ktalk-bridge
    webhook_configs:
      - url: "http://127.0.0.1:8080/alertmanager"
        send_resolved: true
        http_config:
          authorization:
            type: Bearer
            credentials: "super-secret-token"
```

## Example outbound JSON sent to KTalk

```json
{
  "room_id": "!your-room-id:example.com",
  "thread_id": null,
  "format": "plain",
  "message": "[FIRING] InstanceDown ...",
  "mentions": ["@oncall", "@devops"]
}
```

## Build for Linux from Linux/macOS

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ktalk-alertmanager-bridge .
```

## Build for another architecture

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ktalk-alertmanager-bridge .
```

## Notes

- `format` is passed to KTalk exactly as configured.
- `thread_id` can be `null`.
- `mentions` is always taken from config.
- Message text is generated from the Alertmanager webhook payload.
