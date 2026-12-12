# The village foreman (docs/adr/0089): Hermes Agent, pinned by digest, plus the fleet MCP bridge and the village
# profiles. Upgrading Hermes = bumping the digest in a PR, tested first in the spike-hermes sandbox.
FROM docker.io/nousresearch/hermes-agent@sha256:0baca7f8fc79c3cac0b06d3537e8d2e98b5ee1283f2d7d73a763d42cabfa579b

COPY foreman/fleet_mcp.py foreman/entrypoint.sh foreman/check-platforms.sh foreman/config.yaml foreman/default-SOUL.md /foreman/
COPY foremen/ /foremen/
RUN /opt/hermes/.venv/bin/python3 /foreman/fleet_mcp.py --selftest \
	&& chmod 0755 /foreman/entrypoint.sh /foreman/check-platforms.sh \
	&& /foreman/check-platforms.sh --selftest \
	&& FOREMAN_OWNER_LOGIN=x /foreman/check-platforms.sh /foreman/config.yaml \
	&& ls /foremen/*/SOUL.md >/dev/null

USER 10000:10000
ENTRYPOINT ["/foreman/entrypoint.sh"]
