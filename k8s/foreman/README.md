# foreman

The village foremen (docs/adr/0089): Hermes Agent, one gateway, one profile per village (`foremen/<village>/`).
Plain manifests in the `k8s/provisioner` chart-wrapper pattern so the deploy branch can pin the image
(`k8s/image-foreman.yaml`, values-key `.images.foreman`, written by `docker.yml`'s `foreman` job).

Owned by infra-bootstrap (the parent's boundary): the `foreman` namespace (labels `fleet.bnei.dev/client`,
`pod-security.kubernetes.io/enforce: baseline`, because the init container chowns as root), the Infisical identity
and the InfisicalSecret producing `foreman-creds` (`CLAUDE_CODE_OAUTH_TOKEN`, for now the fleet's own;
`FLEET_CLIENT_TOKEN`, core's `FLEET_CLIENT_TOKEN_FOREMAN`; `API_SERVER_KEY`, also given to the game server), and the
ArgoCD Application pointing here.

Test a change in the `spike-hermes` sandbox first. Talk to a village from inside the cluster:
`POST foreman.foreman.svc:8642/p/<village>/v1/responses` with `Authorization: Bearer $API_SERVER_KEY`.
