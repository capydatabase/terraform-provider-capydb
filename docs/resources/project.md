---
page_title: "capydb_project Resource - capydb"
description: |-
  A CapyDB project (a dedicated Postgres database cell).
---

# capydb_project (Resource)

A CapyDB project (a dedicated Postgres database cell). Provisioning and deletion run as
asynchronous jobs which this resource waits on (bounded by the `timeouts` attribute, 20 minutes by
default).

The project **plan** is derived from the organization's billing state and cannot be configured
here. The CapyDB API does not support renaming projects, so changing `name` forces a replacement.

**Deleting a production project needs an approval from a person.** The control plane does not let
an API key approve its own production delete, so `terraform destroy` (or a replacement) of a
project whose `environment` is `production` stops before calling the API until an organization
admin creates a delete approval on the project's settings page in the CapyDB dashboard. Set the
token as `CAPYDB_APPROVAL_TOKEN` and run apply again within 10 minutes. `non_production` projects
delete without one.

## Example Usage

```terraform
# Minimal: CapyDB picks the region, environment defaults server-side.
resource "capydb_project" "app" {
  name = "my-app"
}

# Pin the region and mark the project as non-production.
data "capydb_regions" "available" {}

resource "capydb_project" "staging" {
  name        = "my-app-staging"
  region      = data.capydb_regions.available.regions[0].slug
  environment = "non_production"

  timeouts = {
    create = "30m"
    delete = "30m"
  }
}
```

## Schema

### Required

- `name` (String) Project name. The CapyDB API does not support renaming projects, so changing the
  name forces a replacement.

### Optional

- `region` (String) Region id to place the project in (see the `capydb_regions` data source). Omit
  to let CapyDB pick. Changing it forces a replacement. The retired name `hel1` is refused at plan
  time; write `eu-north-1`, the id of the same region. State that still holds `hel1` refreshes to
  `eu-north-1` without replacing the database.
- `environment` (String) Environment label, either `production` or `non_production`. Updatable in
  place.
- `always_on` (Boolean) Whether the database is exempt from pausing when idle. Defaults to `true` for `production` and `false` for `non_production`; changing the environment without setting this re-derives it. `true` needs the Ship or Business plan; on Vibe the default is always `false`. Updatable in place.
- `postgres_version` (String) Postgres major version for the database (`16`, `17`, `18`, or `19`).
  Omit for the platform default (see the `capydb_postgres_versions` data source). Set on create
  only: a different value on an existing project is a plan error, never a replacement of the
  database. A value above the database's major tells you to run
  `capydb upgrade major --project <id> --target-major <major>` (or upgrade from the dashboard) and plan
  again; a value below it (the database was upgraded outside Terraform) tells you to set the major the
  database now runs. Refresh records the live major in state after an upgrade.
- `timeouts` (Attributes) (see [below for nested schema](#nestedatt--timeouts))

### Read-Only

- `id` (String) Project id.
- `postgres_channel` (String) Release channel of the database's Postgres major: `previous` (oldest
  generally available major), `stable` (proven GA majors, including the default), `current` (newest
  GA major) or `beta` (upstream pre-release). Read from the API on every refresh, so it follows a major upgrade
  or a re-classification of the major. Null while the database is still provisioning.
- `postgres_warning` (String) What CapyDB does not guarantee for this database, set only when its
  Postgres major is not production ready (the beta channel). Null otherwise.
- `slug` (String) URL-safe project slug derived from the name.
- `plan` (String) Project plan (e.g. `vibe`, `ship`, `business`). Derived from the organization's
  billing state; never configurable.
- `primary_instance_id` (String) Identifier of the database cell the project runs in.
- `state` (String) Lifecycle state of the project.
- `organization_id` (String) Owning organization id.
- `database_name` (String) Name of the underlying Postgres database.

<a id="nestedatt--timeouts"></a>

### Nested Schema for `timeouts`

Optional:

- `create` (String) Bound on waiting for the asynchronous provision job. Defaults to 20m.
- `delete` (String) Bound on waiting for the asynchronous deletion job. Defaults to 20m.

## Import

Projects can be imported by id:

```shell
terraform import capydb_project.app <project-id>
```
