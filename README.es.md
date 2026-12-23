# schemy

`schemy` es una CLI en Go para manejar esquemas declarativos y migraciones de PostgreSQL. Genera planes con [Stripe pg-schema-diff](https://github.com/stripe/pg-schema-diff), ejecuta SQL con `pgx`, guarda un historial propio con checksums SHA-256 y conserva compatibilidad de directorio con Atlas.

Documentación en inglés: [README.md](README.md)

## Instalación rápida

Instala el último release en Linux o macOS (`amd64` y `arm64`):

```bash
curl -fsSL https://raw.githubusercontent.com/kevin-guzman/schemy/main/install.sh | sh
```

El instalador verifica el archivo descargado contra `checksums.txt` del release. Como root instala por defecto en `/usr/local/bin`; sin privilegios usa `$HOME/.local/bin`. También puedes fijar la versión y el destino:

```bash
curl -fsSL https://raw.githubusercontent.com/kevin-guzman/schemy/main/install.sh -o install-schemy.sh
SCHEMY_VERSION=v0.2.1 SCHEMY_INSTALL_DIR="$HOME/.local/bin" sh install-schemy.sh
rm install-schemy.sh
```

Ejemplo para un Dockerfile basado en Alpine:

```dockerfile
FROM alpine:3.23

ARG SCHEMY_VERSION=latest

RUN apk add --no-cache ca-certificates curl tar \
    && curl -fsSL https://raw.githubusercontent.com/kevin-guzman/schemy/main/install.sh -o /tmp/install-schemy.sh \
    && SCHEMY_VERSION="$SCHEMY_VERSION" SCHEMY_INSTALL_DIR=/usr/local/bin sh /tmp/install-schemy.sh \
    && rm /tmp/install-schemy.sh \
    && schemy --version
```

`latest` se resuelve al construir esa capa. Docker puede reutilizar su caché en builds posteriores; fija una versión para imágenes de producción reproducibles o usa `--no-cache` cuando quieras actualizar intencionalmente al último release.

## Estado

La primera versión incluye:

- `schemy init`
- `schemy diff`
- `schemy generate <nombre>`
- `schemy up`
- `schemy down`
- `schemy status`
- `schemy validate`
- `schemy baseline`
- `schemy clone` y `schemy clone setup`
- entornos, fuentes ordenadas, directorios y comando posterior configurables en YAML
- generación y validación de `atlas.sum`
- migraciones Atlas existentes con nombres `<version>_<nombre>.sql`
- bloqueo advisory por base de datos para `up`, `down` y `baseline`
- migraciones transaccionales atómicas y migraciones no transaccionales reanudables

## Declarar schemy como herramienta del proyecto

```bash
go get -tool github.com/kevin-guzman/schemy/cmd/schemy@latest
```

Esto registra `schemy` en el `go.mod` del proyecto. Después se puede ejecutar sin instalarlo globalmente:

```bash
go tool schemy --help
go tool schemy generate add_phone --env local
go tool schemy up --env runtime
```

Para actualizar la herramienta declarada:

```bash
go get -tool github.com/kevin-guzman/schemy/cmd/schemy@latest
go mod tidy
```

## Instalación global

```bash
go install github.com/kevin-guzman/schemy/cmd/schemy@latest
```

Durante desarrollo:

```bash
git clone https://github.com/kevin-guzman/schemy.git
cd schemy
go build -o bin/schemy ./cmd/schemy
```

## Configuración

`schemy init` crea un `schemy.yaml`. Una configuración equivalente al proyecto `agents_processor` sería:

```yaml
version: 1
default_environment: local

environments:
  local:
    url: ${DATABASE_URL}
    # El usuario de esta instancia necesita permiso para CREATE/DROP DATABASE.
    dev_url: postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable
    schema:
      # Se ejecutan exactamente en este orden.
      dir: internal/infrastructure/database/schema
      sources:
        - tenant.sql
        - tenant_config.sql
        - user.sql
        - platform_role.sql
        - permission.sql
        - user_platform_role.sql
        - role.sql
        - role_permission.sql
        - tenant_user.sql
        - tenant_user_role.sql
        - team.sql
        - team_user.sql
        - tenant_key.sql
        - channel.sql
        - channel_credential.sql
        - channel_bot_phone_allowlist.sql
        - inbox.sql
        - inbox_channel.sql
        - contact.sql
        - contact_identity.sql
        - conversation.sql
        - inbox_notification_config.sql
        - notification_delivery.sql
        - message.sql
        - message_provider_data.sql
        - tag.sql
        - conversation_tag.sql
        - conversation_note.sql
        - webhook_event.sql
        - audit_log.sql
        - row_level_security.sql
    migrations:
      dir: internal/infrastructure/database/migrations
      down_dir: .schemy/down
    history_table: schemy.migrations
    post_generate:
      command: sqlc generate

  runtime:
    url: ${DATABASE_URL}
    migrations:
      dir: internal/infrastructure/database/migrations
      down_dir: .schemy/down
    history_table: schemy.migrations
```

Las rutas relativas se resuelven desde la ubicación del YAML. Los elementos de `schema.sources` se resuelven desde `schema.dir`; si no se define `dir`, conservan el comportamiento anterior y se resuelven desde el YAML. También se acepta `source_dir` como alias explícito de `dir`. Una fuente puede ser un archivo o un directorio; dentro de un directorio, los `.sql` se leen en orden lexicográfico. Las variables `${VAR}` se expanden desde el entorno.

### Clonar datos entre ambientes

La primera versión de clonación copia todas las tablas de usuario del ambiente origen. El esquema debe existir previamente en el destino y tener las mismas columnas. Crea el perfil interactivamente:

```bash
schemy clone setup development
```

Esto agrega una configuración equivalente a:

```yaml
clones:
  development:
    from: runtime
    to: local
    mode: replace # también puede ser append
    tables:
      all: true
```

Después ejecuta `schemy clone development`. `replace` pide confirmación, vacía las tablas destino sin usar `CASCADE`, copia los datos con `COPY` y actualiza sus secuencias. En automatizaciones se puede confirmar con `--yes`. `append` conserva las filas existentes y agrega las del origen.

La copia usa una instantánea consistente del origen y una transacción en el destino. Las tablas se ordenan por sus foreign keys; los ciclos entre tablas se rechazan por ahora. Los esquemas internos `pg_*`, `information_schema`, `schemy` y `atlas_schema_revisions` no se copian.

## Flujo de trabajo

```bash
# Muestra la versión instalada; ambas formas son equivalentes.
schemy version
schemy --version

# Compara la base local real con los esquemas declarados.
schemy diff --env local

# Reconstruye las migraciones en una base temporal y genera el cambio.
schemy generate add_phone --env local

# Generar solamente la migración up (sin archivo de rollback).
schemy generate add_phone --env local --up-only

# Ejecuta las pendientes en un entorno.
schemy up --env runtime

# Revierte la última migración generada por schemy.
schemy down --env runtime

schemy status --env runtime
schemy validate --env runtime

# Registra hasta una versión exacta sin ejecutar SQL.
schemy baseline --to 20261130235959 --env runtime
```

`generate` no usa el estado mutable de `url` como punto de partida: reproduce todas las migraciones en una base temporal creada sobre `dev_url`, y compara el resultado con `schema.sources`. Esto evita generar una migración incompleta porque una base local tenga cambios manuales.

## Compatibilidad con Atlas

El archivo ascendente se guarda como:

```text
migrations/20261130235959_add_phone.sql
```

Después de generar, `schemy` reescribe `migrations/atlas.sum` usando el mismo formato y algoritmo acumulativo de Atlas. Por eso Atlas puede seguir leyendo el directorio. La migración, el rollback y el nuevo `atlas.sum` se preparan primero en archivos temporales. `post_generate` se ejecuta antes de publicarlos; si falla o no existe, Schemy elimina sus temporales y no cambia sus artefactos publicados. Schemy tampoco sobrescribe una migración o rollback que haya aparecido mientras se ejecutaba el comando. Los cambios externos hechos por `post_generate` no se pueden revertir y pueden permanecer; el error lo indica explícitamente.

El reverso se guarda fuera de ese directorio:

```text
.schemy/down/20261130235959_add_phone.sql
```

Esto es intencional: Atlas interpreta todo `.sql` del directorio de migraciones como un cambio ascendente. Para migraciones antiguas creadas por Atlas, `up`, `status`, `validate` y `baseline` funcionan directamente; `down` requiere agregar manualmente el archivo reverso correspondiente.

## Adoptar una base existente

La adopción no ejecuta de nuevo las migraciones ni elimina el historial de Atlas. Primero verifica que la base realmente coincida con el esquema declarado y después registra las migraciones en el historial independiente de `schemy`:

```bash
schemy diff --env local
# Debe responder: Environment local is in sync.

schemy baseline --to 20261130235959 --env runtime
schemy validate --env runtime
```

`baseline --to` registra los archivos hasta la versión exacta indicada sin ejecutar su SQL. El historial vive por defecto en `schemy.migrations`, esquema que se excluye de la comparación declarativa. La tabla de Atlas se conserva, pero `schemy` no la consulta ni la modifica. No ejecutes `baseline` hasta comprobar el `diff`: por definición, el comando confía en que todas las migraciones registradas ya están representadas en la base.

## Notas operativas

- `dev_url` debe apuntar a PostgreSQL, no a una base efímera específica; `schemy` crea y elimina bases temporales en esa instancia.
- Las migraciones se ejecutan en orden lexicográfico de versión.
- Un checksum aplicado que ya no coincide detiene `up` y `validate`.
- Los planes conservan `statement_timeout`, `lock_timeout` y advertencias de riesgo producidas por `pg-schema-diff`.

### Concurrencia y atomicidad

`up`, `down` y `baseline` mantienen un advisory lock de sesión durante toda la operación y usan la misma conexión. PostgreSQL aísla estos locks por base de datos; Schemy deriva de forma determinista la clave de 64 bits desde `history_table` mediante SHA-256. Distintas bases o tablas de historial no se bloquean entre sí. Un segundo `up` espera, vuelve a leer el historial y normalmente termina aplicando cero migraciones. El lock se libera incluso cuando falla el SQL o se cancela el contexto.

Una migración sin operaciones prohibidas dentro de una transacción ejecuta todos sus statements y registra el historial en una sola transacción. Si falla cualquier statement, la inserción del historial o el commit, no queda ningún cambio del esquema ni registro aplicado. Los timeouts y `check_function_bodies` generados se conservan y después se restauran en la conexión. Los archivos SQL manuales continúan soportados como un cuerpo transaccional.

### SQL no transaccional y estados

Cuando una migración generada contiene `CREATE INDEX CONCURRENTLY` o `DROP INDEX CONCURRENTLY`, Schemy cambia automáticamente a ejecución con checkpoints:

- registra `running` antes del statement y `failed` con el error de PostgreSQL ante un fallo controlado;
- guarda cuántos statements terminaron y un reintento continúa en el primero incompleto;
- solo registra `applied` cuando todos terminan;
- `status` muestra estados como `failed(1/2)` y `validate` rechaza cualquier estado parcial;
- un checksum modificado o una colisión con un objeto diferente siguen siendo errores; nunca se ignoran.

Para otro comando de PostgreSQL que deba ejecutarse fuera de una transacción, agrega `-- schemy:nontransactional` en una línea propia. Si el archivo contiene varios comandos, usa marcadores `-- Statement N` para que cada uno tenga su checkpoint. Sin la directiva, un comando no transaccional no reconocido se intenta dentro de la transacción atómica y PostgreSQL lo rechaza sin conservar cambios anteriores.

Existe una ventana inevitable si el proceso muere después de que PostgreSQL confirma una operación no transaccional pero antes de guardar el checkpoint. El registro queda `running` y Schemy se niega a repetirlo a ciegas: hay que inspeccionar PostgreSQL y reconciliar ese statement. Además, algunos fallos de índices concurrentes dejan un índice inválido que PostgreSQL exige eliminar antes del reintento. Estas limitaciones no afectan las migraciones transaccionales.

La tabla de historial evoluciona automática e idempotentemente. A instalaciones existentes se agregan `status`, `direction`, `completed_statements`, `total_statements`, `current_statement`, `error` y `updated_at`. Los registros anteriores conservan `applied` o `baseline`; la ausencia de registro significa `pending`.

## Integración con PostgreSQL 18

El script reproducible levanta una base limpia, prueba generación, `atlas.sum`, `up`, `down`, `status`, `validate`, `diff`, concurrencia, rollback transaccional y reanudación no transaccional, y siempre elimina contenedor y volumen:

```bash
./test/integration/run.sh
```

El servicio de Compose publica PostgreSQL en el puerto `55432`.

## Publicar un release

Los releases se crean a partir de tags con versión semántica. Primero publica el commit y después el tag:

```bash
git push origin main
git tag -a v0.2.0 -m "Release v0.2.0"
git push origin v0.2.0
```

El workflow de GitHub Actions:

- valida dependencias, pruebas y `go vet`;
- crea un GitHub Release con archivos para Linux, macOS y Windows en AMD64 y ARM64;
- adjunta `checksums.txt` con hashes SHA-256;
- genera las notas del release desde el historial de GitHub;
- publica imágenes `linux/amd64` y `linux/arm64` en `ghcr.io/kevin-guzman/schemy`.

Usa un tag nuevo para cada intento. No muevas ni reutilices un tag de versión ya publicado.
