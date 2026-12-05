# Terraform Provider for GetStream.io

[![Registry](https://img.shields.io/badge/registry-linguado--dev%2Fgetstream-blueviolet)](https://registry.terraform.io/providers/linguado-dev/getstream/latest)

Manage [GetStream.io](https://getstream.io) application configuration —
channel types and app-level settings — as infrastructure-as-code.
`getstream_channel_type` refreshes fully from the API on read for `terraform plan`
drift detection. `getstream_app_settings` refreshes the fields you manage, but
write-only secrets (`sqs_secret`, `sns_secret`) are never returned by the API, so
they are kept from configuration rather than refreshed.

Published to the Terraform Registry as **`linguado-dev/getstream`**. This is a
maintained hard fork of the abandoned `talesporto/terraform-provider-getstreamio`
(see [ATTRIBUTION.md](./ATTRIBUTION.md)).

## Using the provider

```hcl
terraform {
  required_providers {
    getstream = {
      source  = "linguado-dev/getstream"
      version = "~> 0.3.1"
    }
  }
}

provider "getstream" {
  # api_key / api_secret may be set here, or via the STREAM_API_KEY and
  # STREAM_API_SECRET environment variables (STREAM_KEY / STREAM_SECRET, the
  # Go SDK names, are also accepted).
  app_name = "my-app" # optional wrong-app guard (also STREAM_APP_NAME)
}

resource "getstream_channel_type" "messaging" {
  name               = "messaging"
  reactions          = true
  replies            = true
  max_message_length = 5000
  automod            = "disabled"
}

# Assert you are pointed at the intended app.
data "getstream_app" "this" {}
```

### Authentication

The provider resolves each credential from its attribute first, then falls back to
environment variables when the attribute is unset/empty:

1. Provider `api_key` / `api_secret` attributes.
2. `STREAM_API_KEY` / `STREAM_API_SECRET` env vars (or `STREAM_KEY` / `STREAM_SECRET`).

If you prefer Terraform input variables, wire them into the attributes yourself
(`api_key = var.getstream_api_key`) and set them however Terraform supports,
including `TF_VAR_getstream_api_key` — this feeds tier 1 above, it is not a separate
provider mechanism. See `examples/provider`.

The optional `app_name` attribute (or `STREAM_APP_NAME`) makes the provider verify
the credentials resolve to an app with that name, guarding against pointing an
environment's Terraform at the wrong app.

### Resources & data sources

| Name | Kind | Description |
|---|---|---|
| `getstream_channel_type` | resource | Channel type + config (feature toggles, retention, automod, blocklist, commands, grants). Full CRUD + import. |
| `getstream_app_settings` | resource | App-level settings singleton (`/api/v2/app`): SQS/SNS event delivery, webhooks, upload rules, moderation, behavior toggles. Manages the subset you declare. |
| `getstream_command` | resource | Custom chat slash-command (name, description, args, set). Referenced by name from `getstream_channel_type.commands`. Full CRUD + import. |
| `getstream_video_call_type` | resource | Stream Video call type (settings, notification settings, grants as partial JSON / per-role maps; merged into the live type on update). Full CRUD + import. |
| `getstream_app` | data source | App name + organization, for `precondition` assertions. |

> **Note:** `getstream_app_settings` replaces the former `getstream_sqs` resource
> (SQS is now `sqs_url`/`sqs_key`/`sqs_secret` on `getstream_app_settings`, since
> both wrote the same `/api/v2/app` object).

Full reference docs are on the
[Terraform Registry](https://registry.terraform.io/providers/linguado-dev/getstream/latest/docs).

## Requirements

- [Terraform](https://www.terraform.io/downloads.html) >= 1.0
- [Go](https://golang.org/doc/install) >= 1.25 (to build)

## Developing the provider

All commands are schematized in the `GNUmakefile`:

```shell
make build         # go build
make test          # unit tests (no credentials)
make verify-creds  # non-destructive credential + wrong-app-guard check (needs .env)
make testacc       # full acceptance tests — real, destructive CRUD (needs .env)
make docs          # regenerate registry docs (tfplugindocs)
make check         # pre-PR gate: fmt + vet + build + unit tests
```

For local acceptance runs, copy `.env.template` to `.env` (gitignored) and fill in a
**throwaway/dev** app's credentials — see [`docs-dev/local-testing.md`](./docs-dev/local-testing.md).

> ⚠️ Acceptance tests and `terraform apply` perform destructive CRUD against the app
> the credentials resolve to. Only ever point them at a non-production app.

## Releasing

Push a `v*` tag on `main`; `.github/workflows/release.yml` runs GoReleaser to build,
GPG-sign, and publish the release, which the Terraform Registry ingests
automatically.

## License

[MPL-2.0](./LICENSE).
