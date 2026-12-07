# Module types and groups

Every `.qbox` manifest may declare one immutable semantic type:

```json
{
  "name": "calendar-assistant",
  "version": "1.0.0",
  "type": "skill"
}
```

Allowed values are:

- `app`: a self-contained application.
- `tool`: one narrow, atomic function.
- `skill`: a multi-step agent capability or workflow.

An omitted or empty `type` is normalized to `app`, preserving compatibility
with existing packages. The type belongs to the signed package manifest and
cannot be changed in module settings.

A newly built package may change its type. Installed lists use the active
package; Sharing uses the offered archive's type and counts its displayed rows
accordingly. See [application metadata](module-metadata.md).

Groups are local presentation state owned by Multidex. Moving a module to
another group does not rewrite its package, change its type, or affect its API
permissions.

Module type also does not constrain the MDX capability surface. For example,
an `app` module may expose an atomic tool and a declarative Skill, while a
Skill step may call a public capability owned by an `app`, `tool`, or `skill`
module. See [the application API](APP_API.md#declarative-skills).

## System groups

Every installation has these groups:

| ID | Title | Default member type |
|---|---|---|
| `apps` | Apps | `app` |
| `tools` | Tools | `tool` |
| `skills` | Skills | `skill` |

System groups cannot be updated or deleted. Custom groups may contain modules
of any type.

All endpoints below are part of the Multidex admin API. Direct trusted-local
requests need no credential. Remote requests follow the normal admin policy
and, when protected, use `Authorization: Bearer <MULTIDEX_ADMIN_TOKEN>`.
Application identity tokens cannot access these endpoints.

## List groups

`GET /api/v1/module-groups`

```json
{
  "groups": [
    {"id":"apps","title":"Apps","order":100,"system":true,"module_count":2},
    {"id":"tools","title":"Tools","order":200,"system":true,"module_count":1},
    {"id":"skills","title":"Skills","order":300,"system":true,"module_count":0}
  ]
}
```

## Read a group

`GET /api/v1/module-groups/{id}`

Returns the same group object, including its current `module_count`, or `404`
when the group does not exist.

## Create a custom group

`POST /api/v1/module-groups`

```json
{"id":"office","title":"Office","order":150}
```

`id` must be 1–40 lowercase alphanumeric or dash characters and must start
with an alphanumeric character. `title` is required and limited to 80
characters. `order` is optional and must be positive; Multidex assigns the
next order when it is omitted.

Returns `201` with the created group. Reserved system IDs and duplicate IDs
are rejected.

## Update a custom group

`PUT /api/v1/module-groups/{id}`

```json
{"title":"Office tools","order":175}
```

Either field may be omitted. Group IDs are stable and cannot be renamed.

## Delete a custom group

`DELETE /api/v1/module-groups/{id}`

Deleting a custom group clears its assignments. Each affected module
immediately returns to the system group implied by its manifest type.

## Assign a module

`PUT /api/v1/modules/{name}/group`

```json
{"group_id":"office"}
```

The module and group must already exist. Pass an empty `group_id` to clear the
override and return the module to its type-derived system group.

`GET /api/v1/status`, `GET /api/v1/modules`, and
`GET /api/v1/modules/{name}/config` expose the normalized module `type` and the
resolved `group_id`. The config response also includes the available `groups`
for the settings UI.
