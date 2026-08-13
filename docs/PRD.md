### 7.3 API Resource Model

```
/api/v1/
├── auth/
│   ├── login                   POST (OIDC redirect)
│   └── token/refresh           POST
├── organizations/
│   ├──                         POST/GET (list)
│   └── {org_id}/
│       ├──                     GET/PUT/DELETE
│       ├── clusters/
│       │   ├──                 POST/GET (list, filterable)
│       │   └── {cluster_id}/
│       │       ├──             GET/PUT/DELETE
│       │       ├── kubeconfig          GET (read-only)
│       │       ├── nodepools/
│       │       │   ├──                 POST/GET (list)
│       │       │   └── {pool_id}/      GET/PUT/DELETE
│       │       ├── loadbalancers/      GET (list, read-only)
│       │       ├── events/             GET (SSE stream, read-only)
│       │       ├── network/            GET/PUT (upsert — ClusterNetwork)
│       │       └── upgrade/            POST (action, not a resource)
│       ├── members/
│       │   ├──                 POST/GET (list)
│       │   └── {member_id}/    GET/PUT/DELETE
│       ├── billing/
│       │   ├── usage/          GET (read-only)
│       │   ├── invoices/       GET (list, read-only)
│       │   │   └── {invoice_id}/
│       │   │       ├──         GET (read-only)
│       │   │       └── pdf     GET (read-only)
│       │   └── payment-methods/
│       │       ├──             POST/GET (list)
│       │       └── {pm_id}/    GET/DELETE
│       ├── registry/
│       │   ├──                 GET/POST/DELETE (org-level registry lifecycle)
│       │   ├── repositories/   GET (list, read-only)
│       │   └── robot-accounts/
│       │       ├──             POST/GET (list)
│       │       └── {ra_id}/    DELETE
│       ├── tickets/
│       │   ├──                 POST/GET (list)
│       │   └── {ticket_id}/
│       │       ├──             GET/PUT
│       │       └── messages/   POST/GET (list)
│       ├── api-tokens/
│       │   ├──                 POST/GET (list)
│       │   └── {token_id}/     GET/DELETE (no update — revoke and recreate)
│       ├── audit-log/          GET (paginated, cursor-based, read-only)
│       └── webhooks/
│           ├──                 POST/GET (list)
│           └── {webhook_id}/   GET/PUT/DELETE
├── regions/                    GET (list, read-only)
└── health                      GET
```

### 7.4 Key API Operations

| Operation | Method | Path | TF Resource | Description |
|---|---|---|---|---|
| Create org | POST | `/api/v1/orgs` | `aether_organization` | Create organization |
| Get org | GET | `/api/v1/orgs/{id}` | `aether_organization` | Read org state |
| Update org | PUT | `/api/v1/orgs/{id}` | `aether_organization` | Update org (name, billing, VAT) |
| Delete org | DELETE | `/api/v1/orgs/{id}` | `aether_organization` | Delete org (requires 0 clusters) |
| List regions | GET | `/api/v1/regions` | `data.aether_regions` | Available regions |
| Create cluster | POST | `/api/v1/orgs/{id}/clusters` | `aether_cluster` | Provision cluster (async) |
| Get cluster | GET | `/api/v1/orgs/{id}/clusters/{cid}` | `aether_cluster` | Read cluster state (poll for status) |
| Update cluster | PUT | `/api/v1/orgs/{id}/clusters/{cid}` | `aether_cluster` | Update cluster config |
| Delete cluster | DELETE | `/api/v1/orgs/{id}/clusters/{cid}` | `aether_cluster` | Delete cluster (async) |
| Upgrade cluster | POST | `/api/v1/orgs/{id}/clusters/{cid}/upgrade` | — (action) | Trigger version upgrade |
| Get kubeconfig | GET | `/api/v1/orgs/{id}/clusters/{cid}/kubeconfig` | `data.aether_kubeconfig` | Download kubeconfig |
| Create node pool | POST | `/api/v1/orgs/{id}/clusters/{cid}/nodepools` | `aether_node_pool` | Add pool (async) |
| Get node pool | GET | `.../nodepools/{pid}` | `aether_node_pool` | Read pool state |
| Update node pool | PUT | `.../nodepools/{pid}` | `aether_node_pool` | Update tier/scale |
| Delete node pool | DELETE | `.../nodepools/{pid}` | `aether_node_pool` | Remove pool (async) |
| Upsert network | PUT | `.../clusters/{cid}/network` | `aether_cluster_network` | Set authorized CIDRs |
| Get network | GET | `.../clusters/{cid}/network` | `aether_cluster_network` | Read network policy |
| Create member | POST | `/api/v1/orgs/{id}/members` | `aether_organization_member` | Invite member |
| Update member | PUT | `.../members/{mid}` | `aether_organization_member` | Change role |
| Delete member | DELETE | `.../members/{mid}` | `aether_organization_member` | Remove member |
| Create webhook | POST | `/api/v1/orgs/{id}/webhooks` | `aether_webhook` | Register webhook |
| Update webhook | PUT | `.../webhooks/{wid}` | `aether_webhook` | Update URL/events |
| Delete webhook | DELETE | `.../webhooks/{wid}` | `aether_webhook` | Remove webhook |
| Create API token | POST | `/api/v1/orgs/{id}/api-tokens` | `aether_api_token` | Generate token |
| Delete API token | DELETE | `.../api-tokens/{tid}` | `aether_api_token` | Revoke token |
| List LBs | GET | `.../clusters/{cid}/loadbalancers` | `data.aether_loadbalancers` | Read-only LB list |
| Get usage | GET | `/api/v1/orgs/{id}/billing/usage` | `data.aether_usage` | Current period |
| List invoices | GET | `/api/v1/orgs/{id}/billing/invoices` | `data.aether_invoices` | History |
| Stream events | GET | `.../clusters/{cid}/events` | — (SSE, portal only) | Real-time events |
| Create ticket | POST | `/api/v1/orgs/{id}/tickets` | — (portal/CLI) | Support ticket |
| List audit log | GET | `/api/v1/orgs/{id}/audit-log` | — (portal/CLI) | Audit trail |

### 7.5 Webhook Events (outbound)

Tenants register webhook URLs to receive push notifications:

| Event | Payload Summary |
|---|---|
| `cluster.created` | Cluster ID, region, status |
| `cluster.ready` | Cluster ID, endpoint, kubeconfig available |
| `cluster.upgraded` | Cluster ID, old version, new version |
| `cluster.deleted` | Cluster ID |
| `cluster.degraded` | Cluster ID, reason, affected nodes |
| `node.replaced` | Cluster ID, old node, new node, reason |
| `loadbalancer.created` | Cluster ID, service name, external IP, DNS |
| `loadbalancer.deleted` | Cluster ID, service name |
| `invoice.generated` | Org ID, invoice ID, amount, period |
| `security.cve_critical` | Cluster ID, image, CVE list, severity |
| `ticket.updated` | Ticket ID, new status, responder |

---

