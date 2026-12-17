FROM "golang:${GOLANG_VERSION:-1.27}-trixie" AS Build
ENV CGO_ENABLED=0

WORKDIR /workspace
COPY go.mod go.sum ./
COPY pkg ./pkg
COPY sda ./sda
WORKDIR /workspace/sda
SHELL ["bash", "-c"]
RUN set -ex; for p in cmd/*; do go build -buildvcs=false -o "${p/cmd\//sda-}" "./$p"; done

FROM gcr.io/distroless/static-debian13

COPY --from=Build /workspace/sda/sda-* /usr/local/bin/
COPY --from=Build /workspace/sda/cmd/auth/frontend /frontend
COPY --from=Build /workspace/sda/schemas /schemas

USER 65534
