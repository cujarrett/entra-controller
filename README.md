# entra-controller

Entra app registrations as Kubernetes resources.

```yaml
apiVersion: entra.local.lab/v1alpha1
kind: EntraApp
metadata:
  name: demo-api
  namespace: guest-demo
```

The controller makes one Entra app registration for each `EntraApp`. The app takes its name and URI from the object's namespace and name. One pod identity can sign in as it: the service account with the same name, in the same namespace. `Ready` turns `True` once Entra matches. Sign-in can take a little longer.

## What it does

- **Create:** registers the app and tags it with the cluster, namespace and name that own it.
- **Sign-in:** adds a service principal, and a federated credential that trusts the pod's SPIFFE identity.
- **Drift:** every 5 minutes, puts its settings back.
- **Conflict:** leaves alone an app that another object owns, or one made by hand.
- **Delete:** removes the app with the object, but only if that object owns it. Entra keeps it for 30 days.

## Security

- **Sign-in:** trades the pod's SPIFFE identity for a Microsoft Graph token. It has no client secret.
- **Permission:** `Application.ReadWrite.OwnedBy`, which covers only apps the controller owns.
- **Namespaces:** `--namespace-prefix` names which ones may have apps. It is required.
- **Ownership:** it acts on an app only when the owner tag matches and it is the app's only owner in Entra.
- **Added access:** a secret, certificate, redirect URI, scope, owner or second federated credential added in Entra turns `Ready` to `False`.
- **Errors:** `status` holds a fixed message. The controller log has the details.

## Flags

| Flag | Value |
|---|---|
| `--entra-tenant-id` | The tenant |
| `--entra-client-id` | The controller's own app |
| `--entra-principal-id` | The controller's own service principal, which owns each app it creates |
| `--cluster-name` | Recorded on each app, so clusters sharing a tenant stay apart |
| `--namespace-prefix` | Such as `guest-` |
| `--oidc-issuer` | HTTPS address of SPIRE's OIDC endpoint |
| `--spiffe-trust-domain` | The pods' SPIFFE trust domain |

## Development

`make test` runs the tests against a local API server and a fake Entra. `make lint` runs the linter.
