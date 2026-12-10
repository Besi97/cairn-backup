FROM golang:1.27.4-trixie
RUN apt-get update \
    && apt-get install -y --no-install-recommends docker.io docker-cli iptables \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY cli/go.mod cli/go.sum ./
RUN go mod download
COPY cli/ ./
ENV container=docker DOCKER_HOST=unix:///var/run/docker.sock TMPDIR=/cairn-bind-fixture
RUN mkdir -m 1777 /cairn-bind-fixture
CMD ["dockerd", "--host=unix:///var/run/docker.sock", "--storage-driver=vfs"]
