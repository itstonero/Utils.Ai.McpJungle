FROM debian:bookworm-slim

# OCI image labels
LABEL org.opencontainers.image.source="https://github.com/itstonero/Utils.Ai.McpJungle"
LABEL org.opencontainers.image.description="MCPJungle - Self-hosted MCP Gateway for developers and enterprises"
LABEL org.opencontainers.image.title="MCPJungle"
LABEL org.opencontainers.image.vendor="mcpjungle"

# The build is handled by goreleaser; this image adds the runtimes needed by
# Node-based stdio MCP servers and the gcloud CLI.
RUN apt-get update \
 && apt-get install -y --no-install-recommends curl gnupg apt-transport-https ca-certificates \
 && curl -fsSL https://deb.nodesource.com/setup_20.x | bash - \
 && curl -fsSL https://packages.cloud.google.com/apt/doc/apt-key.gpg \
    | gpg --dearmor -o /usr/share/keyrings/cloud.google.gpg \
 && echo "deb [signed-by=/usr/share/keyrings/cloud.google.gpg] https://packages.cloud.google.com/apt cloud-sdk main" \
    > /etc/apt/sources.list.d/google-cloud-sdk.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends nodejs google-cloud-cli \
 && rm -rf /var/lib/apt/lists/*

RUN useradd --system --create-home mcpjungle

# Copy the binary from the build stage
COPY mcpjungle /mcpjungle

USER mcpjungle

EXPOSE 8080
ENTRYPOINT ["/mcpjungle"]

# Run the Registry Server by default
CMD ["start"]
