# build
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/agents ./cmd/agents

# runtime: node base so the opencode/claude CLIs can run
FROM node:22-slim
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g opencode-ai @anthropic-ai/claude-code \
 && useradd -o -m -u 1000 agents
COPY --from=build /out/agents /usr/local/bin/agents
USER agents
WORKDIR /deployment
ENTRYPOINT ["agents"]
CMD ["serve", "--deployment", "/deployment"]
