# Docker Deployment

Quick setup for running `agents` with Docker Compose.

## Setup

Start by entering the deploy directory:
```bash
cd deploy
```

1. **Create `.env` file** with your tokens:
   ```bash
   cat > .env <<EOF
   AGENTS_GITHUB_TOKEN=ghp_your_token
   ANTHROPIC_API_KEY=sk-your-api-key
   OPENROUTER_API_KEY=your-openrouter-key
   EOF
   ```

2. **Copy the example deployment**:
   ```bash
   cp -r ../examples/basic deployment
   ```

3. **Configure `deployment/config.json`**:
   - Set `repo.github` and `repo.clone_url` (or `repo.path`) to your repository
   - Set `dashboard.host` to `"0.0.0.0"` (listen inside container)
   - Set `dashboard.origin` to your external URL (e.g., `http://127.0.0.1:46180`)
   - Set `cookie_secure` to `true` if behind HTTPS, otherwise `false`

4. **Handle volume permissions** (if not running as UID 1000):
   ```bash
   sudo chown -R 1000 deployment
   ```
   The container runs as UID 1000; adjust permissions or the deployment user owning the mounted volume.

5. **Build the image**:
   ```bash
   docker compose build
   ```

6. **Create the first admin user**:
   ```bash
   read -s AGENTS_ADMIN_PASSWORD
   export AGENTS_ADMIN_PASSWORD
   docker compose run --rm -e AGENTS_ADMIN_PASSWORD agents admin create admin --deployment /deployment
   ```
   `compose.yaml`'s `environment:` block only passes through the vars it
   lists (the ones from `.env`); `AGENTS_ADMIN_PASSWORD` isn't one of them,
   so exporting it in your shell alone doesn't reach the container —
   `-e AGENTS_ADMIN_PASSWORD` on the `run` command is what actually forwards
   it.

7. **Start the service**:
   ```bash
   docker compose up -d
   ```

8. **Access** at `http://127.0.0.1:46180` with username `admin`.

See `docker compose logs -f` for logs; `docker compose down` to stop.
