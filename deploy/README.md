# Docker Deployment

Quick setup for running `agents` with Docker Compose.

## Setup

1. **Create `.env` file** and add your GitHub token:
   ```bash
   echo "AGENTS_GITHUB_TOKEN=ghp_your_token" > .env
   ```

2. **Copy the example deployment**:
   ```bash
   cp -r ../examples/basic deployment
   ```

3. **Configure the deployment**. Edit `deployment/config.json`:
   - Set `repo.github` to your repository
   - Set `repo.clone_url` or `repo.path` to your repository
   - Adjust `dashboard.host` to `"0.0.0.0"` (to listen inside container)
   - Set `dashboard.origin` to your externally visible URL (e.g., `http://127.0.0.1:46180`)
   - Set `dashboard.cookie_secure` to `true` if behind HTTPS, `false` otherwise
   - Configure agents and schedules as needed

4. **Create the first admin user**:
   ```bash
   docker compose run --rm -e AGENTS_ADMIN_PASSWORD=your-secure-password agents admin create admin --deployment /deployment
   ```

5. **Start the container**:
   ```bash
   docker compose up -d
   ```

6. **Access the dashboard** at `http://127.0.0.1:46180` and log in with username `admin`.

## Model provider credentials

Add environment variables to `.env` for your model providers:
- Claude: `ANTHROPIC_API_KEY`
- OpenRouter: `OPENROUTER_API_KEY`
- OpenCode: provide tokens for your configured providers

These are passed through to the `claude` and `opencode` CLI commands running inside the container.

## Viewing logs

```bash
docker compose logs -f
```

## Stopping

```bash
docker compose down
```
