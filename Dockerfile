# The base images are pinned by the digest of their index, for both architectures: Dependabot updates them.
# Built on the runner's own platform and cross-compiled by Go.
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
ARG TARGETOS TARGETARCH
# The release workflow passes the tag; a local build reports "dev".
ARG VERSION=dev
# Only tests/ sets it.
ARG TAGS=
WORKDIR /source
# The modules of go.mod, checked against go.sum: downloaded again only when one of them changes.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# vendor/ only exists in this stage: it holds what the binary is built from, licenses included.
RUN go mod vendor
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -tags="$TAGS" -ldflags="-s -w -X main.version=${VERSION}" -o /out/functions ./cmd/functions
RUN mkdir -p /out/licenses/go && cp LICENSE /out/licenses/ && cp /usr/local/go/LICENSE /out/licenses/go/ && \
    find vendor -type f \( -iname 'LICENSE*' -o -iname 'COPYING*' -o -iname 'NOTICE*' -o -iname 'PATENTS*' \) \
        ! -name '*.go' -exec cp --parents {} /out/licenses/ \;

# gVisor and Deno, pinned with their digest. An update of either is a change of its own, checked by
# tests/ on both architectures.
FROM debian:13-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS runtimes
ARG TARGETARCH
ARG GVISOR=20261225.0
ARG DENO=v2.9.10
RUN apt-get update -qq && apt-get install -qq -y --no-install-recommends bzip2 ca-certificates curl unzip >/dev/null
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) arch=x86_64; \
        gvisor=62c1c7910492298b960f37fe2a7e4528de4a815c8ff86e675708bbaf55891f6da0777d1e8258324497fbe1c8a51d7f655be03876328e111c03f903f64eeb439b; \
        deno=8e107a598f66d9d48f1999265db7a6e9fc4f3454c30a1a0fe5e02b7ea46f2cd4 ;; \
      arm64) arch=aarch64; \
        gvisor=7dbfea4010d7ff4603968b6af93dd13e0d244ca261090adf18d076518c73ed240ec45f045cb7ba9073c4813669eee4fa0c869453c71ecb6e30081c955eec194a; \
        deno=7db6b9499516daa42aab31c1ae5fefe95f091721b1fd664a89b8917ae25fb9a4 ;; \
      *) echo "no functions on $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSLo /g "https://storage.googleapis.com/gvisor/releases/release/$GVISOR/$arch/gvisor.tar.bz2"; \
    echo "$gvisor  /g" | sha512sum --check --quiet; \
    curl -fsSLo /d "https://dl.deno.land/release/$DENO/deno-$arch-unknown-linux-gnu.zip"; \
    echo "$deno  /d" | sha256sum --check --quiet; \
    mkdir -p /gvisor /rootfs/bin /rootfs/proc /rootfs/dev /rootfs/tmp /rootfs/etc /rootfs/run/call /rootfs/run/host /rootfs/function /rootfs/platform; \
    tar xjf /g -C /gvisor; unzip -q /d -d /rootfs/bin; \
    ldd /rootfs/bin/deno | grep -o '/[^ ]*' | while read -r lib; do mkdir -p "/rootfs$(dirname "$lib")"; cp -L "$lib" "/rootfs$lib"; done; \
    cp /etc/ssl/certs/ca-certificates.crt /rootfs/etc/; touch /rootfs/etc/hosts

FROM debian:13-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979
RUN apt-get update -qq && apt-get install -qq -y --no-install-recommends ca-certificates tini >/dev/null && \
    rm -rf /var/lib/apt/lists/* && useradd --uid 65532 --no-create-home functions
COPY --from=runtimes /gvisor /gvisor
# What a sandbox sees: Deno, its libraries, and the platform's own code.
COPY --from=runtimes /rootfs /rootfs
COPY sandbox /rootfs/platform
COPY --from=build /out/functions /rootfs/platform/functions
COPY --from=build /out/functions /functions
COPY --from=build /out/licenses /licenses
# The CLI bundles with the Deno that runs: docker run --entrypoint deno ... bundle.
RUN ln -s /rootfs/bin/deno /usr/local/bin/deno
EXPOSE 8006
# Starts as root only to give its cgroup to the user 65532, then becomes that user for good.
ENTRYPOINT ["/functions"]
CMD ["serve"]
