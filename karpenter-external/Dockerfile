# liqoctl is baked in because the joiner drives peering by invoking it:
# `liqoctl peer` is three phases that each need both kubeconfigs open at once,
# and importing Liqo as a Go library would pin Kubernetes libraries a minor
# version behind the ones Karpenter needs.
#
# LIQO_VERSION must match the hub's Liqo chart AND the version each machine
# installs in cloud-init. All three are one number; keep them together.
ARG LIQO_VERSION=v1.2.0
# sha256 of liqoctl-linux-amd64.tar.gz at that version. Moves with it:
#   curl -sfL <release url> | sha256sum
# The same pair is in pkg/bootstrap/provision.sh, for the machines.
ARG LIQOCTL_SHA256=88c81be5abfe118bb5d7d45cfde6787267b26bbd5d1c2430486f7017146bf15f
# Must satisfy the `go` line in go.mod, which follows Karpenter's.
ARG GO_VERSION=1.26

# Both helper stages run on the BUILD machine, not the target: one only
# downloads and the other cross-compiles, so neither needs emulation.
FROM --platform=$BUILDPLATFORM alpine:3.21 AS liqoctl
ARG LIQO_VERSION
ARG LIQOCTL_SHA256
ARG TARGETARCH
# The image redistributes liqoctl, so Apache-2.0 4(a) wants the license shipped
# with it and the release tarball holds only the binary. Same tag, so the text
# matches what it ships next to. (Liqo has no NOTICE file; 4(d) does not apply.)
RUN apk add --no-cache curl tar \
 && arch="${TARGETARCH:-amd64}" \
 && curl -sfL -o /tmp/liqoctl.tar.gz "https://github.com/liqotech/liqo/releases/download/${LIQO_VERSION}/liqoctl-linux-${arch}.tar.gz" \
 && echo "${LIQOCTL_SHA256}  /tmp/liqoctl.tar.gz" | sha256sum -c - \
 && tar -xz -C /usr/local/bin -f /tmp/liqoctl.tar.gz liqoctl \
 && chmod 0755 /usr/local/bin/liqoctl \
 && mkdir -p /licenses/liqo \
 && curl -sfL "https://raw.githubusercontent.com/liqotech/liqo/${LIQO_VERSION}/LICENSE" \
    -o /licenses/liqo/LICENSE

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETARCH
WORKDIR /src
# Modules first, so editing the controller does not re-download Karpenter.
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY pkg/ pkg/
# The binary links Karpenter core (Apache-2.0); ship its license and its
# NOTICE beside it (sections 4(a) and 4(d)), read from the exact module
# version that was compiled in. The other modules it links are not covered.
RUN CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH:-amd64}" \
      go build -trimpath -ldflags="-s -w" -o /out/controller ./cmd/controller \
 && mkdir -p /licenses/karpenter \
 && cp "$(go list -m -f '{{.Dir}}' sigs.k8s.io/karpenter)/LICENSE" /licenses/karpenter/LICENSE \
 && cp "$(go list -m -f '{{.Dir}}' sigs.k8s.io/karpenter)/NOTICE" /licenses/karpenter/NOTICE

# static, not base: both binaries are statically linked Go. `nonroot` is uid
# 65532, which is what runAsUser in the chart expects.
FROM gcr.io/distroless/static:nonroot
COPY --from=liqoctl /usr/local/bin/liqoctl /usr/local/bin/liqoctl
COPY --from=liqoctl /licenses/ /licenses/
COPY --from=build /licenses/ /licenses/
COPY --from=build /out/controller /controller
USER 65532
ENTRYPOINT ["/controller"]
