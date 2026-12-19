# Recording image: VHS plus the Go toolchain, curl and the vukem CLI.
FROM ghcr.io/charmbracelet/vhs:v2.0.1@sha256:fa3ee7d3a83ff04336b62cb9071ba81ad6a8ef3f55942d15b3d3cc40252b961c
RUN apt-get update && apt-get install -y --no-install-recommends curl ca-certificates \
	&& rm -rf /var/lib/apt/lists/*
ADD https://go.dev/dl/go1.27.4.linux-amd64.tar.gz /tmp/go.tgz
RUN tar -C /usr/local -xzf /tmp/go.tgz && rm /tmp/go.tgz
ENV PATH=/usr/local/go/bin:/root/go/bin:$PATH
COPY vukem /usr/local/bin/vukem
