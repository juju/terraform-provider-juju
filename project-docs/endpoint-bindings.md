# Application endpoint bindings

An endpoint uses its own binding when specified. Otherwise it uses the
application default, which falls back to the model's `default-space`. If the
model has no default configured, the fallback is `alpha`.

**An explicit binding is not the same as inheriting the default.** Choosing
`data` means using that space even if the default later changes. Inheriting
means following the default.

## Reading bindings

Juju reports the effective space, not whether it was chosen explicitly. Keep
previously tracked bindings even when they match a default, but record the
space Juju actually reports so changes remain visible. For untracked bindings,
keep only values that differ from their applicable default. On import, no
bindings are tracked yet, so only those differences are recorded.

### Unchanged configuration

The model default is `alpha`. The application default and both named bindings
are explicitly set to `data`:

```hcl
endpoint_bindings = [
  { space = "data" },
  { endpoint = "valkey-client", space = "data" },
  { endpoint = "valkey-peers", space = "data" },
]
```

After apply, refresh keeps both tracked bindings even though they match the
application default. If the bindings in Juju still match the configuration,
`terraform plan` shows:

```text
No changes. Your infrastructure matches the configuration.
```

A fresh import has no tracked bindings. It records the application default
`data` because it differs from `alpha`, but cannot tell that the two named
bindings were explicit.

## Changing bindings

Removing a named binding resets it to the application default. Removing the
application default resets it to the model default. When the application
default changes, endpoints not specified in the update follow it if they were
on the old default; endpoints on other spaces stay where they are.

### Changing the application default

In this separate example, only `valkey-client` is explicitly bound to `data`;
`valkey-peers` inherits the application default. Change just that default
from `data` to `public`. The expected plan shows the default entry replaced
in the set (binding excerpt, not captured output):

```diff
  # juju_application.valkey will be updated in-place
  ~ resource "juju_application" "valkey" {
      ~ endpoint_bindings = [
          - {
              - space = "data"
            },
          + {
              + space = "public"
            },
            # (1 unchanged element hidden)
        ]
    }
```

On apply, `valkey-client` stays on `data`. `valkey-peers` moves to `public`
even though it has no line in the plan: it follows the application default.
