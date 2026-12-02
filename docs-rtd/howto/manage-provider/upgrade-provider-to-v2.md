---
myst:
  html_meta:
    description: "Complete guide for upgrading the Terraform Provider for Juju from v1.x to v2.0.0."
---

(upgrade-to-terraform-provider-juju-v-2)=
# Upgrade the provider to v2

The v2 version of the Terraform provider:

- Doesn't introduce any breaking changes to resources.
- Adds support for Juju 4.x controllers.
- Drops support for Juju 2.9 controllers.

## Before you upgrade

Check which version of Juju your controller is running before deciding whether to upgrade.

- **Juju 2.9 controllers are not supported in v2.** If you are using v1 against a Juju 2.9 controller, do not upgrade to v2. We will keep supporting 2.9 controller in the v1 track for security and bug fixes.
- **Juju 3.x controllers:** Run `terraform apply` with the latest v1.5 patch release before switching to v2.
- **Juju 4.x controllers:** v2 is the first provider release to support Juju 4.

## Upgrade steps

### Update Terraform state with v1.5

Complete this step if you're upgrading an existing v1/v0 deployment. For a new deployment, go directly to the v2 steps below.

An upgrade from v0 -> v1 -> v2 is necessary to upgrade the schema of resources as they are stored in your state.

1. Set the Juju provider version constraint to `~> 1.5.0` in your Terraform configuration.
2. Run `terraform init -upgrade` to install the latest v1.5 patch release.
3. Run `terraform plan` to review any changes, then run `terraform apply` while still on v1.5.
   Run the apply even if the plan shows no infrastructure changes, a plan alone does not save updates to Terraform state.

Wait for the apply to succeed before changing the version constraint to v2.

### [Optional] Verify the state migration

After applying with v1.5, run this read-only check from the same Terraform configuration and workspace.
To see what changed, run it before the v1.5 apply as well and compare the output.
The command requires `jq` and prints only schema versions and identifying metadata, not resource attribute values. Don't save or share the unfiltered state, which can contain secrets.

```bash
terraform state pull | jq '
  .resources[]
  | select(.mode == "managed" and (.type | startswith("juju_"))) as $resource
  | $resource.instances[]
  | {
      module: ($resource.module // "root"),
      resource: ($resource.type + "." + $resource.name),
      index: .index_key,
      schema_version
    } + (if $resource.type == "juju_application"
         then {identity_present: (.identity.id != null)}
         else {} end)
'
```

Check the `schema_version` of each instance of the following resource types that appears in your state:

| Expected `schema_version` | Resource types |
| --- | --- |
| `1` | `juju_application`, `juju_integration`, `juju_machine`, `juju_secret`, `juju_ssh_key` |
| `2` | `juju_access_model`, `juju_access_secret`, `juju_offer` |

If the version already matched before the apply, it doesn't need to change.
If any listed instance is below its expected version, stay on v1.5 and verify that the apply succeeded in the same workspace with refresh enabled before checking again.

For `juju_application`, the command also reports whether Terraform has saved a resource identity, which is separate from `schema_version` and the resource's `id` attribute.
With Terraform CLI 1.12 or later, expect `identity_present: true` after refreshing and applying with v1.5.

### Switch to v2

1. Update the provider version constraint in your Terraform configuration:

   ```hcl
   terraform {
     required_providers {
       juju = {
         source  = "juju/juju"
         version = "~> 2.0"
       }
     }
   }
   ```

2. Run `terraform init -upgrade` to download the new provider version.
3. Run `terraform plan` to review any changes before applying.

