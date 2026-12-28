# pays-once with the usual languages and databases, for computers without Linux namespaces of their own.
#   docker run --rm --security-opt seccomp=unconfined --security-opt apparmor=unconfined --security-opt systempaths=unconfined --cap-add SYS_ADMIN -v "$PWD:/work" pays-once run /work
FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod *.go ./
COPY sim ./sim
COPY docs ./docs
COPY probe ./probe
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /pays-once .

FROM node:24-bookworm
RUN apt-get update && apt-get install -y --no-install-recommends python3 python3-venv python3-pip php-cli php-curl php-sqlite3 php-mysql php-pgsql php-mbstring php-xml composer ruby-full build-essential postgresql redis-server mariadb-server sqlite3 && rm -rf /var/lib/apt/lists/*
COPY --from=build /usr/local/go /usr/local/go
COPY --from=build /pays-once /usr/local/bin/pays-once
ENV PATH="/usr/local/go/bin:${PATH}"
ENTRYPOINT ["pays-once"]
