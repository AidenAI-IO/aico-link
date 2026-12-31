FROM node:22.23.2-bookworm-slim@sha256:48e4b67d85f87bd551df43704e24d252f56cc5f8e9718841aace50f19948f0f9 AS node

FROM debian:trixie-slim@sha256:3a39a0592364683e6bab97937b72cad5a8fa6dcbbee90edb3bb48c7f8e94f258

ARG DEBIAN_FRONTEND=noninteractive

COPY scripts/debian-apps/debian.sources /etc/apt/sources.list.d/debian.sources

RUN dpkg --add-architecture armhf \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
        autoconf \
        automake \
        binutils-arm-linux-gnueabihf \
        binutils \
        ca-certificates \
        cmake \
        curl \
        file \
        g++-arm-linux-gnueabihf \
        gcc-arm-linux-gnueabihf \
        git \
        flite1-dev:armhf \
        libmpg123-dev:armhf \
        libsndfile1-dev:armhf \
        libsonic-dev:armhf \
        libssl-dev:armhf \
        libtool \
        libutfcpp-dev \
        make \
        ninja-build \
        patch \
        pkg-config \
        zlib1g-dev:armhf \
    && rm -rf /var/lib/apt/lists/*

# Only the build container needs Node to prepare the embedded Agent Web UI.
COPY --from=node /usr/local/ /usr/local/
