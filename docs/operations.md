# Operations

## Joining a cluster

Registration is the one endpoint agents reach before they have any credentials, so it is authorised by a **join token** instead. The server holds a single root secret (`--join-secret`, `--join-secret-file`, or `OTTERSCALE_SERVER_JOIN_SECRET`) and refuses to start without one; each cluster's token is derived from that secret and the cluster's name.

`LinkService.IssueAgentValues` renders everything a joining cluster needs in one call: the token, the URLs it registers against, the cluster-admin binding for the caller, and the Harbor robot its tenant operator authenticates as. It also returns a short URL serving the identical bytes, so the file can be piped straight into Helm.

The cluster-admin binding always holds the caller. `extra_users` adds more people by OIDC subject; `extra_groups` adds client roles, so that everyone carrying one can manage the whole cluster, every Workspace in it included. Give `extra_groups` the client role's name as Keycloak spells it (`ops-team`): the server adds the `oidc:` prefix itself. It rejects a name that is empty, starts or ends with whitespace, already starts with `oidc:`, or is longer than 255 characters, before it touches Harbor; whitespace is rejected rather than trimmed. See [Granting access to groups](#granting-access-to-groups) for what a client role is and how to set one up.

That procedure is **restricted to platform administrators**, who carry the dashboard client's `admin` client role (`oidc:admin` once the OIDC middleware has prefixed it): what they return authorises claiming a cluster, and thereby cluster-admin on it.

### The CA

An agent verifies the server with its image's system roots, so a privately signed certificate has to be trusted out of band. Read it from the control plane's own Secret and create it on the joining cluster:

```console
$ kubectl -n otterscale-system get secret otterscale-ca \
    -o jsonpath='{.data.ca\.crt}' | base64 -d > ca.crt
$ kubectl --context downstream -n otterscale-system \
    create secret generic otterscale-ca --from-file=ca.crt
```

Nothing is needed when the certificate chains to a public CA, and the rendered values then carry no CA settings at all.

### Installing

Flux has to be installed on the joining cluster first: nothing reconciles a `HelmRelease` until its controllers and CRDs exist. Then fetch the values and install:

```console
$ curl -fsSL "$URL" | helm install otterscale-agent-flux \
    otterscale/otterscale-agent-flux -n otterscale-system \
    --version "$VERSION" -f -
```

Against a bare IP the certificate is necessarily privately signed, so add `-k`:

```console
$ curl -fsSLk "$URL" | helm install otterscale-agent-flux \
    otterscale/otterscale-agent-flux -n otterscale-system \
    --version "$VERSION" -f -
```

`helm install -f <url>` does not work here, and not for want of a flag: Helm fetches a `-f` URL with no TLS options at all, and `--ca-file` and `--insecure-skip-tls-verify` apply to pulling charts, not to reading values. Fetching with `curl` and piping into `-f -` covers both cases with one command.

### Chart versions

`$VERSION` is the `version` field `IssueAgentValues` returns alongside the values, and the same version heads the file as a comment, so it can be read off a saved copy without going back to the response. It matters because the values are written against one version of this chart's schema: install a different one and Helm's deep merge accepts the file while quietly dropping whatever moved.

The two nested releases need no flag. The rendered file pins `otterscale-agent` and `flux` itself, which is why an install reproduces instead of following whatever the chart repository released most recently. To override a pin, pass `--set agent.version=` or `--set flux.version=` on the command above: `--set` beats `-f`. That is the only way in: the `otterscale-agent-values` and `flux-values` ConfigMaps the file references merge into the target chart's own values, not into the umbrella chart's `version` keys.

What this does and does not give you:

- A token authorises **one cluster**. An agent holding `prod`'s token cannot register as `staging`, so a compromised agent cannot take over another cluster's traffic.
- A rejected token changes nothing. The check runs before any state is touched, so a bad registration cannot displace the agent currently serving that cluster.
- Join tokens **do not expire** and cannot be revoked one by one. Rotating the root secret invalidates every token at once, after which each agent needs its new token. It also changes the Harbor robot secret each cluster is issued.
- The URL **does** expire, an hour after it was issued, and the unguessable id in its path is the only thing authorising the fetch. Treat the URL as the credential it is. Re-issuing costs nothing: the values are derived, so the same request always gets the same file.
- A re-issue has to pass the same `extra_users` and `extra_groups` again. The server keeps no record of a cluster's administrators: each file lists the caller and what its own request names. A request without `extra_groups` renders no `clusterAdmin.groups`, so re-applying that file takes cluster-admin away from the groups, and a user left out of `extra_users` loses it the same way. A client that sends no `extra_groups` cannot keep a cluster's groups.
- The id carries no information. The cluster name, the cluster-admin identities and the cluster's addresses stay on the server, out of shell history, terminal scrollback and any proxy log the URL passes through.
- Outstanding URLs are held in the server's memory, so a restart invalidates them. Issue a new one; nothing else is affected, and the procedure returns the file inline as well, so a dashboard never depends on the URL surviving.
- Fetching the URL is free of side effects. It performs no writes and does not contact Harbor, so Helm retrying, Flux reconciling or an operator re-running the install cannot disturb a cluster that is already running.
- The rendered file carries the join token and the Harbor robot secret inline, which puts them in the Helm release **and** in the `HelmRelease` object — readable by anyone who can `get helmrelease`, a wider group than can read Secrets. To keep them out, create the Secrets yourself and point `agent.existingSecret` and the chart's `valuesFrom` at them.
- Registration sends the token, so the server URL should be `https://`. The agent warns at startup when it is plain HTTP to a remote host — legitimate only when something else (a service mesh, for instance) provides the transport security.

## Granting access to groups

Access can be granted to a Keycloak group instead of to each of its members, through a **client role** of the dashboard's Keycloak client (the client the server verifies tokens for, `--keycloak-client-id`; the OtterScale chart sets it to `otterscale-dashboard`). A token carries the client roles its user holds, directly or through a group, and the server presents each one to Kubernetes as a group named `oidc:` followed by the role's name. With Keycloak configured as below, the dashboard's token carries no Keycloak group names, so what is granted is the client role, not the group: renaming the group cannot change who holds it, and two subgroups of the same name under different parents stay apart.

### Chart versions it needs

- **Cluster-admin groups** (`extra_groups`, `clusterAdmin.groups`) need the agent chart, `otterscale-agent`, 1.2.7 or later on the joining cluster. Earlier versions ignore `clusterAdmin.groups` without an error, so the groups get no binding. The agent values pin the chart to a range (`1.2.x`), and Flux installs the newest release in that range the chart repository has; check that a mirrored repository has 1.2.7 or later.
- **The Keycloak settings below**, the roles claim taking only the dashboard client's roles and Harbor reading `harbor_roles`, need the OtterScale chart 1.1.4 or later. With an earlier one, Workspaces and bindings still work for client roles, but a role of the same name under another client counts too, and Harbor matches a Workspace's group list against Keycloak group names instead of client roles.

### Setting up a client role

Once per group, in the Keycloak admin console of the realm OtterScale signs in to:

1. **Clients** → `otterscale-dashboard` → **Roles** → **Create role**. Name it after what it grants, for instance `ops-team`.
2. **Groups** → the group → **Role mapping** → **Assign role**, filter by clients, and pick the role.

Members of the group, and members of its subgroups, carry the role from their next token on. Nothing else needs to change as people join or leave the group. Renaming the group, or moving it under another parent, keeps the roles assigned to the group itself. A move does change what its members inherit: the roles of the old parent are gone from their next token, and the new parent's take their place.

Three rules apply to the name:

- Only client roles of `otterscale-dashboard` count. A role of the same name under another client is not the same grant.
- `admin` already means platform administrator: the server lets anyone carrying it issue agent values and join clusters. Do not use it to grant anything else.
- `harbor_admin` (the OtterScale chart's `harborOIDC.adminGroup`) already means Harbor system administrator: anyone carrying it administers Harbor, every project included. Assigning it to a group makes the group's members Harbor administrators, and naming it in a Workspace's group list or a binding hands that Workspace or binding to every Harbor administrator. Do not use it to grant anything else.

These rules, and the absence of group names from the token, rely on how Keycloak writes roles into the dashboard's token: its client role mapper has to name `otterscale-dashboard` as its client. Left without a client, the mapper writes the user's roles from every client into the same claim, and an `admin` role of any client then counts as platform administrator. The OtterScale chart configures this on install and upgrade. If you manage Keycloak yourself, set it on the dashboard client's roles mapper (its client ID option), and add no group membership mapper to that client. With Harbor, also add the two mappers that write the dashboard client's roles to the `harbor_roles` claim Harbor reads its groups from, one on the dashboard client and one on the Harbor client, and the Harbor administrator role: [Turning it off](https://github.com/otterscale/helm-charts/blob/main/otterscale/README.md#turning-it-off) in the OtterScale chart's README lists each setting.

### Where the name goes

- **A Workspace's group list** (the `subject` of each entry of `spec.groups`) and **`extra_groups` of `IssueAgentValues`**: the name as Keycloak spells it, `ops-team`. The tenant operator and the server add the prefix, and reject a name that is empty, starts or ends with whitespace, or is longer than 255 characters. They also reject a name that already has the prefix, `oidc:ops-team`: it would get the prefix a second time and match nobody. So do not name a client role with a leading `oidc:`.
- **A binding you write yourself**, with `kubectl` or a manifest, and **the agent chart's `clusterAdmin.groups`**: the name Kubernetes sees, `oidc:ops-team`:

      kubectl create clusterrolebinding ops-view --clusterrole=view --group=oidc:ops-team

### When a change takes effect

- **Someone is removed from the group**, or the role is unassigned from it: the next token they get lacks the role, and the server refuses them from then on. A token already issued keeps working until it expires, though: the server checks the token's signature, not Keycloak, so that is up to the realm's access token lifespan, five minutes unless the realm sets its own. Signing them out does not shorten it.
- **An individual member is removed** from a Workspace, or a binding is deleted: no token is involved, and Kubernetes applies it on the next request. Only the cluster-wide metrics pages may keep the old answer for up to 30 seconds (see [Who sees which metrics](#who-sees-which-metrics)).

### Renaming or deleting a client role

Renaming a client role, or deleting it, replaces or withdraws the grant: everything that names the old role silently matches nobody. Update each place that names it:

- the group list of each Workspace that lists it;
- the cluster-admin groups of each cluster joined with it in `extra_groups`, by re-issuing the agent values with the new name in `extra_groups`, along with the users and other groups the cluster already has, and re-applying them, or by editing `clusterAdmin.groups` in the cluster's agent values;
- every binding written by hand for `oidc:<old name>`;
- if it is the Harbor administrator role (`harbor_admin` by default), the OtterScale chart's `harborOIDC.adminGroup`, followed by an upgrade of the chart. Harbor recognises its administrators by that name, so until then nobody signing in through Keycloak is a Harbor administrator.

Reorganising Keycloak groups needs none of this; only a change to the role itself does.

### Harbor

Harbor creates an OIDC user's account the first time that user signs in to Harbor directly. Until then, the dashboard's requests to Harbor on their behalf are refused with `401`, and nothing the dashboard does creates the account. This is the same for someone who reaches a Workspace only through a group as for an individual member: before using a Workspace's registry through the dashboard for the first time, sign in to Harbor's own web page once.

## Operating the server

The server keeps its tunnel state in memory, which shapes how it is deployed:

- **Run a single replica.** Cluster registrations, allocated loopback addresses, and live tunnel sessions live in the process that accepted them. A second replica would have its own registry and its own CA, so agents registered against one replica cannot be reached through the other, and requests routed to the wrong replica fail with "cluster not registered". Horizontal scaling needs shared state and tunnel affinity, which the current design does not provide.
- **Restarts re-key every agent.** The tunnel CA is generated at startup and never persisted, so agent certificates issued before a restart stop being trusted. Agents detect the dropped session and re-register automatically with exponential backoff, but their clusters are unreachable until they do — expect a short interruption after every restart or redeploy.
- **Agent certificates are short-lived** (24 hours) by design. Renewal happens through the same re-registration path, so no manual rotation is required.
- **Two ports must be reachable:** `8299` for the API and `8300` for the tunnel. Agents need both — the first to register, the second to stay connected.

## Monitoring

`/metrics` serves OpenTelemetry-derived Prometheus metrics, including per-procedure call counts and latencies from the ConnectRPC interceptor. The endpoint requires a bearer token like every other route; point a Prometheus scrape job at it with an `oauth2:` section using the same Keycloak client. See [api.md](api.md#additional-endpoints).

A background reaper detects disconnected tunnel clients and removes stale registrations, so `ListLinks` reflects the clusters that are actually reachable rather than every cluster that ever registered.

## Who sees which metrics

Metrics are no longer shared by every signed-in user (see [api.md](api.md#additional-endpoints)). A Workspace member sees their own namespaces through `/prometheus-tenancy`; the cluster-wide pages need cluster metrics access on that cluster. To give it to someone who is not cluster-admin, bind the ClusterRole the otterscale-agent chart ships from 1.2.0 on (`kubectl get clusterrole otterscale:metrics-cluster-view` shows whether a cluster has it), on each cluster they should see:

    kubectl create clusterrolebinding metrics-view-<name> --clusterrole=otterscale:metrics-cluster-view --user=<their OIDC subject>

`--group=oidc:<client role>` works too, for a client role of the dashboard's client assigned to a Keycloak group (see [Granting access to groups](#granting-access-to-groups)). A Keycloak group's own name matches nobody as long as Keycloak is set up as that section describes, with no group membership mapper on the dashboard client: the server puts the entries of a token's `groups` claim under the same `oidc:` prefix. Do not bind `system:authenticated`: it includes every ServiceAccount, so any Pod could then query Prometheus directly. To open cluster metrics to all users, bind the `oidc:` name of a client role every user carries. A grant takes effect on the next request for someone who has used only the Workspace pages, since the server never asked about the cluster for them; for anyone it has already refused at cluster scope, and for a revoked binding, it takes up to 30 seconds, the server's cache of these answers.

An application a Workspace installs queries its own namespace through `/prometheus-tenancy` with its ServiceAccount token. To give it access, bind the ClusterRole the otterscale-agent chart ships from 1.2.5 on (`kubectl get clusterrole otterscale:metrics-workspace-view` shows whether a cluster has it) with a RoleBinding in that namespace, not a ClusterRoleBinding, which would open every namespace:

    kubectl -n <namespace> create rolebinding metrics-view-<name> --clusterrole=otterscale:metrics-workspace-view --serviceaccount=<namespace>:<name>

The role is `get pods`, the question the server asks for the namespace scope, so the token can also read every Pod's spec in that namespace: bind it to a ServiceAccount that only queries metrics. A ServiceAccount already bound to `view`, `edit` or `admin` there needs no other binding. The server checks the token and the binding through the agent, which needs `system:auth-delegator`; the chart binds it from 1.2.5 on, and with an older chart ServiceAccount requests get `503` while signed-in users are unaffected. A revoked binding or a deleted token Secret stops working within 30 seconds.

The application verifies the server against `ca.crt` in the ConfigMap `otterscale-root-ca.crt` in its own namespace. From 1.2.5 on, the chart creates a trust-manager `Bundle` of that name from the Secret the chart's `trustedCA.secretName` value names (the [CA](#the-ca) above) when that is set and the cluster serves `trust.cert-manager.io/v1alpha1`; trust-manager then keeps the ConfigMap in every namespace, new ones included, and replaces it when the CA is renewed. trust-manager reads the source from its trust namespace, which must be the agent's (`otterscale-system`). On a cluster that gets trust-manager after the agent chart, the `Bundle` appears at the chart's next upgrade. A certificate that chains to a public CA needs none: `trustedCA.secretName` is empty and no `Bundle` is made.

The server and the dashboard must be upgraded together, and so must the kubevirt module on every cluster with VMs: upgrade it to chart 1.2.0 in the same window. A new server with an old dashboard gives regular users 403 on every chart (the old dashboard asks for cluster scope everywhere); an old server with a new dashboard answers `/prometheus-tenancy` with 404. It answers `/prometheus-shared` with 404 too, so the GPU, KubeVirt and Ceph capacity cards are empty for everyone, admins included, until the server is upgraded. The new dashboard's compute charts select VM metrics by `namespace`, which kubevirt 1.2.0 keeps as the VM's own namespace (`honorLabels: true`); under 1.1.1 it is `kubevirt` for every VM, so compute charts are empty for everyone, admins included, until the module is upgraded. Modules are installed per cluster at a pinned chart version, so no cluster, externally joined ones included, moves to 1.2.0 by itself. Agents need no change beyond the kube-rbac-proxy release.

## Upgrading the metrics path

prometheus-stack 1.2.0 puts kube-rbac-proxy in front of Prometheus and closes port 9090; an agent from this release queries the proxy on 9091. Neither works with the other's older version, so upgrade both, prometheus-stack first; charts are empty in between. To keep an older prometheus-stack serving a new agent for a while, set `--proxy-prometheus-url=http://prometheus-stack-kube-prom-prometheus.monitoring.svc:9090`, which sends no token.

### Clusters managed externally

A cluster joined before this release runs the otterscale-agent chart version the hub pinned at the time (1.1.x), which does not grant the agent access to the proxy or set its environment. The hub now pins 1.2.x for newly joined clusters only. To move an existing cluster, either:

- re-issue its agent values (the dashboard's import flow, or `LinkService.IssueAgentValues`) with the same `extra_users` and `extra_groups` as before, and re-apply them; or
- upgrade its `otterscale-agent-flux` release with `agent.version` set to `1.2.x` (the `agent` block in that chart's values, e.g. `agent: {version: "1.2.x"}`; the agent's own settings stay under `agent.values`).

The re-issued file lists only the cluster administrators its own request names. Re-applying one issued without `extra_groups` takes cluster-admin away from the cluster's groups, so a client that sends no `extra_groups` cannot be used for a cluster that has them.

Upgrade prometheus-stack on that cluster in the same window, and use an agent image from an otterscale release that carries this change.

## Troubleshooting

| Symptom                                                                                    | Likely cause                                                                                                                                                       |
| ------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Agent logs a TLS handshake failure against the tunnel                                      | `--external-tunnel-url` does not match the name the agent dials. The certificate is issued for that name and the agent verifies it.                                |
| Registration rejected                                                                      | The token does not match the cluster name, or the server's join secret has been rotated.                                                                           |
| `cluster not registered`                                                                   | The agent has not (re)connected yet, or requests are reaching a second server replica. Run one replica.                                                            |
| Agent warns about plaintext HTTP at startup                                                | `--server-url` is `http://` to a remote host, which exposes the join token in transit. Legitimate only behind a mesh that terminates TLS.                          |
| Every cluster goes unreachable at once, then recovers                                      | The server restarted; its CA is regenerated at startup and agents must re-register.                                                                                |
| Dashboard charts empty; agent logs `failed to read the prometheus CA`                      | prometheus-stack is older than 1.2.0 or not installed, or the agent lacks `get` on the CA Secret.                                                                  |
| Dashboard charts empty; agent logs `prometheus proxy rejected the agent` with `status=403` | kube-rbac-proxy refused the agent: its ServiceAccount is not bound to `prometheuses/api` for that Prometheus (otterscale-agent chart older than 1.2.0).            |
| Dashboard charts empty; agent logs `prometheus proxy rejected the agent` with `status=401` | kube-rbac-proxy rejected the token (TokenReview failed), e.g. the token's audience does not match or the proxy cannot reach kube-apiserver.                        |
| Agent warns `prometheus proxy disabled` at startup                                         | The agent's kube config carries no ServiceAccount token (a local kubeconfig); kube-rbac-proxy needs one, so metrics are off. The kube-apiserver proxy still works. |
| Regular users see empty charts, browser shows `403` on `/prometheus/`                      | The dashboard is older than the server; upgrade both together.                                                                                                     |
| Charts fail with `503` "cannot check metrics access"                                       | The server could not create a SelfSubjectAccessReview through the agent: the tunnel or kube-apiserver is down.                                                     |
| ServiceAccount queries fail with `503` "cannot check this ServiceAccount token"            | The server logs `token review failed`: the agent lacks `system:auth-delegator` (otterscale-agent chart older than 1.2.5), or the tunnel or kube-apiserver is down. |
