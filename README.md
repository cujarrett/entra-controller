<h1 align="center">entra-controller</h1>

<p align="center">
  Microsoft Entra apps, roles and grants as Kubernetes resources.<br>
  Pods sign in with their SPIFFE identity.<br>
  No client secrets.
</p>

<p align="center">
  <a href="https://github.com/cujarrett/entra-controller/actions/workflows/ci.yml"><img src="https://github.com/cujarrett/entra-controller/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
</p>

```yaml
# Register demo-api in Entra.
apiVersion: entra.local.lab/v1alpha1
kind: EntraApp
metadata:
  name: demo-api
  namespace: guest-demo
---
# It offers one role.
apiVersion: entra.local.lab/v1alpha1
kind: EntraAppRole
metadata:
  name: read
  namespace: guest-demo
spec:
  appName: demo-api
  name: Data.Read
---
# orders-api, from another namespace, gets that role.
apiVersion: entra.local.lab/v1alpha1
kind: EntraGrant
metadata:
  name: orders-reads-demo-api
  namespace: guest-demo
spec:
  caller:
    namespace: guest-orders
    name: orders-api
  role:
    name: read
```

The pod `orders-api` can now call `demo-api` with a token from Entra:

```mermaid
flowchart LR
  controller["entra-controller"] -- "app, role, grant" --> entra["Microsoft Entra"]
  pod["orders-api pod"] -- "1. SPIFFE identity" --> entra
  entra -- "2. token with Data.Read" --> pod
  pod -- "3. token" --> api["demo-api"]
```

## Resources

An `EntraApp` is one app registration. Its name in Entra is `platform-<namespace>/<name>`, and its URI is `api://<tenant>/platform-<namespace>/<name>`. One pod identity can sign in as it: the service account with the same name, in the same namespace.

An `EntraAppRole` is one role that an app offers. An `EntraGrant` gives that role to one caller, from any namespace. Both sit in the namespace that owns the role, so that team decides who gets in.

`Ready` turns `True` once Entra accepts the change. Sign-in can take a little longer after a new app, and several minutes longer after a grant.

## What it does

- **Create:** registers the app and tags it with the cluster, namespace and name that own it.
- **Sign-in:** adds a service principal, and a federated credential that trusts the pod's SPIFFE identity.
- **Role:** adds a role to an app, and removes it after its grants are gone.
- **Grant:** gives a caller a role.
- **Drift:** every 5 minutes, puts its settings back.
- **Conflict:** leaves alone an app that another object owns, or one made by hand.
- **Delete:** removes the app and its service principal with the object, but only if that object owns it. Entra keeps both for 30 days.

## Install

You need [SPIRE](https://spiffe.io/docs/latest/spire-about/) with a public OIDC endpoint, its [CSI driver](https://github.com/spiffe/spiffe-csi), and an Entra admin.

1. Make the controller's own Entra app, and let it manage the apps it creates:

   ```bash
   # Microsoft's public IDs, the same in every tenant. Copy them as they are.
   MICROSOFT_GRAPH=00000003-0000-0000-c000-000000000000
   APPLICATION_READWRITE_OWNEDBY=18a4783c-866b-4cc7-a460-3d5e5662c884

   az ad app create --display-name entra-controller --sign-in-audience AzureADMyOrg
   az ad sp create --id <client ID>
   az ad app permission add --id <client ID> \
     --api $MICROSOFT_GRAPH \
     --api-permissions $APPLICATION_READWRITE_OWNEDBY=Role
   az ad app permission admin-consent --id <client ID>
   ```

2. Trust the controller's pod, so it needs no secret:

   ```bash
   az ad app federated-credential create --id <client ID> --parameters '{
     "name": "workload-identity",
     "issuer": "https://<your SPIRE OIDC endpoint>",
     "subject": "spiffe://<trust domain>/ns/entra-controller/sa/entra-controller",
     "audiences": ["api://AzureADTokenExchange"]
   }'
   ```

3. Save this as `kustomization.yaml`, with your own values. Pin `ref` to a commit to choose when you upgrade.

   ```yaml
   resources:
     - https://github.com/cujarrett/entra-controller//config?ref=main
   patches:
     - patch: |
         apiVersion: apps/v1
         kind: Deployment
         metadata:
           name: entra-controller
           namespace: entra-controller
         spec:
           template:
             spec:
               containers:
                 - name: manager
                   args:
                     - --leader-elect
                     - --cluster-name=<any name>
                     - --entra-tenant-id=<tenant ID>
                     - --entra-client-id=<client ID>
                     - --entra-principal-id=<service principal object ID>
                     - --oidc-issuer=https://<your SPIRE OIDC endpoint>
                     - --spiffe-trust-domain=<trust domain>
   ```

4. Run `kubectl apply -k .` in that folder.

The image is built for `linux/amd64`. Deleting a CRD deletes every app, role or grant of that kind, in Entra too.

## Shared roles

Some apps serve every team, and no `EntraApp` stands for them. The operator can let teams add roles to one with `--shared-role`:

```text
--shared-role=temporal-writer=<application object ID>,<service principal object ID>,Temporal.{name}.write
```

A team then sets `sharedRole: temporal-writer` in place of `appName`. Its `name` must be the namespace's own name. In the namespace `orders`, the app offers `Temporal.orders.write`.

Delete every role of a kind before you remove its flag. Without the flag, the controller can't tell which app holds them.

## Security

- **Sign-in:** trades the pod's SPIFFE identity for a Microsoft Graph token. It has no client secret.
- **Permission:** `Application.ReadWrite.OwnedBy`, which covers only apps the controller owns.
- **Grants:** an `EntraGrant` names no Entra IDs. Its role is always one from its own namespace, so it can't reach another team's role.
- **Shared roles:** the `{name}` part must be the name of the namespace, so no team can take another team's name. The name `temporal-system` is refused, because Temporal treats a role on it as that role on every namespace. The controller must co-own the shared app and its service principal, because Entra refuses the change without it. Only one cluster may add roles to a shared app.
- **Namespaces:** an object works in any namespace. Kubernetes RBAC decides who may create one.
- **Ownership:** it acts on an app only when Entra records that it created the app, the owner tag matches, and it is the app's only owner. Anyone in the tenant can copy a tag, but only Entra can write who created an app. A service principal gets or gives a role only when it passes the same check.
- **Tokens:** Entra issues a token for an app only to a caller that holds one of its roles.
- **Added access:** a secret, certificate, redirect URI, scope, role, owner or second federated credential added in Entra turns `Ready` to `False`.
- **Errors:** `status` holds a fixed message. The controller log has the details.

## Limits

Every namespace shares one queue per kind, and Entra limits the roles on an app. Put a `ResourceQuota` in each namespace the controller manages, so no team can use those up for the rest:

```yaml
apiVersion: v1
kind: ResourceQuota
metadata:
  name: entra
  namespace: guest-demo
spec:
  hard:
    count/entraapps.entra.local.lab: "5"
    count/entraapproles.entra.local.lab: "5"
    count/entragrants.entra.local.lab: "5"
```

## Flags

| Flag | Value |
|---|---|
| `--entra-tenant-id` | The tenant |
| `--entra-client-id` | The controller's own app |
| `--entra-principal-id` | The controller's own service principal, which owns each app it creates |
| `--cluster-name` | Recorded on each app, so clusters sharing a tenant stay apart |
| `--oidc-issuer` | HTTPS address of SPIRE's OIDC endpoint |
| `--spiffe-trust-domain` | The pods' SPIFFE trust domain |
| `--shared-role` | Optional, and can be repeated. See [Shared roles](#shared-roles) |

## Development

`make test` runs the tests against a local API server and a fake Entra. `make lint` runs the linter.
