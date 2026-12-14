# The central hub: the fork's published release, installed by sha256 the way a
# box installs its hub, so both ends run one binary. A later pin moves both
# ends: set CLIPROXYAPI_COMMIT to the new release and the two digests to the
# lines of that release's checksums.txt.
ARG DEBIAN_IMAGE=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

FROM ${DEBIAN_IMAGE} AS release
ARG CLIPROXYAPI_COMMIT=e6a5b5d9
ARG CLIPROXYAPI_SHA256_amd64=2f77bd3a3d6284fca4e6ddc640bab06eb4a6a6fb232c3fd3a6501be643373920
ARG CLIPROXYAPI_SHA256_arm64=2a787328e81b46c2d1e4821f5c6b6ef2f607a121441ff20aef5355e44b27d126
ARG TARGETARCH
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) arch=amd64; sum="$CLIPROXYAPI_SHA256_amd64" ;; \
      arm64) arch=aarch64; sum="$CLIPROXYAPI_SHA256_arm64" ;; \
      *) echo "no release for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    url="https://github.com/aphexcx/CLIProxyAPI/releases/download/linux-${CLIPROXYAPI_COMMIT}/CLIProxyAPI_linux-${CLIPROXYAPI_COMMIT}_linux_${arch}.tar.gz"; \
    curl -fsSL --retry 3 -o /tmp/hub.tar.gz "$url"; \
    echo "$sum  /tmp/hub.tar.gz" | sha256sum -c -; \
    mkdir /tmp/hub; \
    tar -xzf /tmp/hub.tar.gz -C /tmp/hub cli-proxy-api; \
    install -m 0755 /tmp/hub/cli-proxy-api /usr/local/bin/cli-proxy-api

FROM ${DEBIAN_IMAGE}
# python3-yaml parses every config the entrypoint writes before it is used;
# curl is the admin road inside the machine (README.md).
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl python3 python3-yaml tzdata \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --home-dir /data --shell /usr/sbin/nologin hub
COPY --from=release /usr/local/bin/cli-proxy-api /usr/local/bin/cli-proxy-api
COPY entrypoint.sh admin.sh hubconfig.py config.template.yaml outside-group.template.yaml /opt/central-hub/
RUN chmod 0755 /opt/central-hub/entrypoint.sh /opt/central-hub/admin.sh \
 && chmod 0644 /opt/central-hub/hubconfig.py /opt/central-hub/config.template.yaml /opt/central-hub/outside-group.template.yaml
ENV CENTRAL_HUB_USER=hub
EXPOSE 8317
ENTRYPOINT ["/opt/central-hub/entrypoint.sh"]
