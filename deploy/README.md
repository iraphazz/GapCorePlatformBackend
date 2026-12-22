# Deploy em produção (um servidor)

Tudo roda com Docker Compose num servidor Linux (uma VPS com 2 GB de RAM basta para começar):
PostgreSQL, API, app web, HTTPS automático (Caddy) e backup diário do banco.

## Primeira vez

1. Aponte o DNS do domínio (ex.: `app.suaempresa.com.br`) para o IP do servidor e libere as portas 80 e 443.
2. No servidor, clone os dois repositórios lado a lado:
   ```
   mkdir ~/gapcore && cd ~/gapcore
   git clone https://github.com/Gapcore/GapCorePlatformBackend
   git clone https://github.com/Gapcore/GapCorePlatform
   ```
3. Configure: `cd GapCorePlatformBackend/deploy && cp .env.prod.example .env` e preencha o `.env`
   (domínio, senha do banco, `SECRET_KEY`, SMTP). Gere a senha do banco e a `SECRET_KEY` com
   `openssl rand -base64 32` e **guarde uma cópia da `SECRET_KEY` fora do servidor** (gerenciador de senhas):
   ela criptografa os tokens do Google, do WhatsApp/Meta e das integrações. Sem ela, um backup restaurado
   não consegue usar essas conexões, e todo mundo precisa conectar de novo.
4. Suba. O token lê o módulo privado do banco e só é usado durante o build:
   ```
   GH_TOKEN=<token com leitura do GapCorePlatformDatabase> docker compose -f docker-compose.prod.yml up -d --build
   ```
5. Crie a empresa e o primeiro admin:
   ```
   docker compose -f docker-compose.prod.yml exec api /api create-company -name "Empresa" -slug empresa -modules crm,world
   docker compose -f docker-compose.prod.yml exec api /api create-user -company empresa -role admin -email ... -password ...
   ```

## Atualizar

```
git -C .. pull && git -C ../../GapCorePlatform pull
GH_TOKEN=... docker compose -f docker-compose.prod.yml up -d --build
```

As migrações do banco rodam sozinhas quando a API sobe.

## Backups

- O serviço `backup` faz um `pg_dump` por dia (hora em `BACKUP_HOUR`, UTC) em `deploy/backups/` e apaga os com mais de
  `BACKUP_KEEP_DAYS` dias.
- **Copie essa pasta para fora do servidor.** Um backup que só existe no mesmo disco não protege contra perder o
  servidor. Ex.: `rclone sync backups remoto:gapcore-backups` num cron diário, ou snapshots automáticos do provedor.
- Backup na hora: `docker compose -f docker-compose.prod.yml exec backup sh /backup.sh once`
- Restaurar (pare a API antes: ela guarda detalhes do banco em memória e daria erro até reiniciar):
  ```
  docker compose -f docker-compose.prod.yml stop api
  docker compose -f docker-compose.prod.yml exec backup sh /backup.sh restore /backups/<arquivo>.dump
  docker compose -f docker-compose.prod.yml start api
  ```
- Teste a restauração de vez em quando, num banco separado.

## Monitoramento

- Saúde: `https://DOMÍNIO/api/health` responde `{"status":"ok","db":"ok"}`. Cadastre essa URL num monitor de
  disponibilidade (UptimeRobot, Better Stack, Healthchecks…) com alerta por e-mail ou WhatsApp.
- Logs: `docker compose -f docker-compose.prod.yml logs -f api` (em produção a API escreve JSON, uma linha por pedido).
