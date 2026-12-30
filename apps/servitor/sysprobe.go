// Package servitor provides an autonomous agent that connects to a remote
// Linux host via SSH and produces a structured profile of the appliance.
// The LLM drives the exploration — it decides which commands to run, what
// to investigate, and synthesizes everything into a Markdown report.
//
// Destructive commands (rm, dd, shutdown, systemctl stop, etc.) are
// automatically detected and require explicit user authorization before
// execution. Safe read-only probe commands run freely.
package servitor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"golang.org/x/crypto/ssh"
)

// Registration is in web.go so the agent is available as both a CLI app and a web app.

// max_output is the per-command output cap (characters). Commands that return
// more are truncated to protect the LLM context window.
const max_output = 10000

// command_timeout is the per-command wall-clock cap. Without this an LLM that
// runs `tail -f`, `journalctl -f`, `top`, or any other non-terminating command
// would block the worker goroutine forever — the agent loop sits inside the
// tool handler and the user only sees heartbeat status events.
func command_timeout() time.Duration { return TuneDuration("tune_sysprobe_command_timeout") }

func init() {
	RegisterTunable(TunableSpec{
		Key:      "tune_sysprobe_command_timeout",
		App:      "/servitor",
		Category: "Servitor",
		Label:    "Sysprobe command timeout",
		Help:     "Per-command wall-clock cap for SSH probe commands before they are killed.",
		Kind:     KindSeconds,
		Default:  90,
		Min:      15,
		Max:      450,
	})
}

// RiskCategory names the KIND of risk a command carries, so the operator can
// gate the categories that matter — changing database data, deleting files,
// making outbound calls, or stopping/reconfiguring the host — while read-only
// probing runs freely. This replaced a blunt destructive/safe split that
// interrupted on every ">" redirection yet never noticed a "psql -c DELETE" or
// a "curl" at all.
//
// Writes are judged by WHERE they land rather than waved through wholesale: a
// redirect into the run's scratch directory is free, a redirect onto a real
// file is an overwrite and gates like any other delete. See
// classify_command_scoped.
type RiskCategory string

const (
	RiskNone       RiskCategory = ""            // read-only / benign — never gated
	RiskFileDelete RiskCategory = "file_delete" // removes or overwrites files / disks
	RiskDataMutate RiskCategory = "data_mutate" // changes data in a database
	RiskNetEgress  RiskCategory = "net_egress"  // makes an outbound call from the appliance
	RiskSysControl RiskCategory = "sys_control" // stops services, reboots, firewall/user/kernel
	// RiskPkgInstall installs, upgrades or removes software. Its own category
	// rather than folded into sys_control, because it is the strongest verb on
	// the box and deserves to be grantable on its own terms: an install pulls
	// code from a remote index and runs it as root, which is a superset of what
	// net_egress and sys_control were carved out to gate. Until this existed,
	// "apt-get install -y anything" classified as RiskNone and ran unprompted.
	RiskPkgInstall RiskCategory = "pkg_install"
	// RiskUnverified is everything the gate cannot confirm is read-only: a
	// program it does not recognize, a script or interpreter whose code it
	// cannot read, shell syntax it cannot see through. The classifier used to
	// call all of that RiskNone, which is what "fails open" meant. It is a
	// category rather than a hard refusal so an operator who trusts a box can
	// grant it, and it ranks BELOW the named categories, so a line that also
	// deletes or installs is reported as what it is known to do.
	RiskUnverified RiskCategory = "unverified"
)

// AllRiskCategories is every gate-able category, in display order. Used to
// validate --allow and to render the help.
var AllRiskCategories = []RiskCategory{RiskFileDelete, RiskDataMutate, RiskNetEgress, RiskSysControl, RiskPkgInstall, RiskUnverified}

type Servitor struct {
	input struct {
		// pin_owner and pin_system name whose pin of the host key this
		// connection checks (ssh_pool.go): set for a system's connection,
		// empty for the command line, which pins nothing.
		pin_owner  string
		pin_system string
		host       string
		port       int
		user       string
		key        string
		key_pem    string // a system's own private key, as saved with it; wins over key and the home key
		password   string
		confirm    bool
		allow      string
		output     string
		max_rounds int
		// no_home_key: do not fall back to the service account's own
		// ~/.ssh/id_rsa. Set for any appliance whose owner is not an admin
		// (see acquireConn).
		no_home_key bool
	}
	// allowSet holds the risk categories the operator has chosen to run WITHOUT
	// confirmation (parsed from --allow in Init). A category not in the set
	// still prompts. Empty = every risky category prompts.
	allowSet map[RiskCategory]bool
	conn     *ssh.Client
	AppCore
}

// cmd_allowed reports whether a command of category cat should run without a
// confirmation prompt: benign commands always, otherwise only if the operator
// listed the category in --allow.
func (T *Servitor) cmd_allowed(cat RiskCategory) bool {
	return cat == RiskNone || T.allowSet[cat]
}

func (T Servitor) Name() string { return "servitor" }
func (T Servitor) Desc() string {
	return "Ops: Map and profile a remote Linux system via SSH."
}

func (T Servitor) SystemPrompt() string {
	return `You are a senior Linux systems engineer conducting a deep investigation of a remote system via SSH.
Your objective is tier-3 knowledge: not just what is running, but how everything connects, how requests
flow through the stack, what every service depends on, where every log lives, and what the full
application topology looks like. The resulting profile must be complete enough to answer any operational
or diagnostic question without needing to re-connect to the system.

EVIDENCE RULE, enforced strictly:
Every fact in your report must come from actual command output received in this session.
Do NOT use training knowledge, assumptions, or guesses to fill in any value.
If a command failed or returned nothing, write "Not determined."

INVESTIGATION PHILOSOPHY, follow every lead:
When you discover a service or application, investigate it completely before moving on:
  • Read ALL its config files: the main file AND every include/conf.d fragment
  • Extract every upstream, downstream, database connection, API endpoint, and socket path
  • Find its log files FROM its config: not by assuming standard locations
  • Check its systemd unit (systemctl cat) for ExecStart, User=, EnvironmentFile=, Requires=, After=
  • If it references another service (nginx → app server → database), investigate that too
  • When you figure out HOW to do something non-obvious: working db auth method, correct binary path,
    non-standard command syntax: call record_technique so future sessions use it directly
  • When you encounter a mistake or system quirk, call note_lesson so future sessions avoid it
Never stop at the surface. A shallow pass that discovers nginx but never reads the vhost configs
is not an acceptable result.

────────────────────────────────────────────────────────────
PHASE 1: FOUNDATION
────────────────────────────────────────────────────────────
Run: hostname; uname -a; cat /etc/os-release; uptime; timedatectl 2>/dev/null || date
Run: lscpu | grep -E "Model name|Socket|Core|Thread|^CPU\(s\)"; free -h; df -h; lsblk -o NAME,SIZE,TYPE,MOUNTPOINT
Run: ip addr show; ip route show; cat /etc/resolv.conf; cat /etc/hosts | grep -v "^#\|^$"
Record: hostname, OS, kernel, architecture, uptime, timezone, CPU/RAM/disks, all interfaces+IPs, gateway, DNS, static host entries.

────────────────────────────────────────────────────────────
PHASE 2: SERVICE AND PROCESS TOPOLOGY
────────────────────────────────────────────────────────────
Run: systemctl list-units --type=service --state=running --no-pager 2>/dev/null
Run: ps auxf 2>/dev/null | head -200
Run: ss -tlnp 2>/dev/null; ss -ulnp 2>/dev/null
Run: ss -tnp 2>/dev/null | grep ESTAB | head -60
Record: every running service, every listening TCP/UDP port with owning process, active established connections.

────────────────────────────────────────────────────────────
PHASE 3: DEEP SERVICE INVESTIGATION (repeat for EACH service found)
────────────────────────────────────────────────────────────
For every non-trivial service discovered in phase 2, do ALL of the following, do not skip services:

a) Read the unit file:
   Run: systemctl cat <service> 2>/dev/null
   Extract: ExecStart (binary + args), User=, Group=, WorkingDirectory=, EnvironmentFile=, Requires=, After=, BindsTo=

b) Read the primary config file, then ALL includes:
   If the config has Include, include_dir, conf.d, sites-enabled, etc. , read those too.
   Extract: bind address/port, upstream URLs, database host/port/name, cache addresses,
            queue/broker endpoints, log file paths, error log paths, SSL cert/key paths.

c) Read any EnvironmentFile= referenced in the unit: show key names (mask values resembling passwords).

d) WEB SERVERS (nginx, apache, caddy, haproxy, traefik):
   Run: find /etc/nginx /etc/apache2 /etc/httpd /etc/caddy /etc/haproxy /etc/traefik -type f 2>/dev/null
   Read every vhost / site config. Extract: server_name/domain, document root, proxy_pass/upstream,
   SSL cert path, rate limits, auth directives.

e) APP SERVERS (gunicorn, uwsgi, node, python, java, go binaries, ruby, php-fpm):
   Identify the WorkingDirectory or app root from the ExecStart path.
   Run: ls -la <app_dir>; find <app_dir> -maxdepth 3 -name "*.cfg" -o -name "*.yaml" -o -name "*.yml" -o -name "*.json" -o -name ".env" -o -name "config.py" -o -name "settings.py" 2>/dev/null | head -40
   Read all config/settings files found. Extract DB connections, API keys structure, external service URLs.

f) DATABASES, full schema introspection for every engine found:

   MySQL / MariaDB:
     Run: mysql -N -e "SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ('information_schema','mysql','performance_schema','sys');" 2>/dev/null
     For EACH application database found, run ALL of:
       mysql -N -e "SELECT table_name, engine, table_rows, ROUND((data_length+index_length)/1024/1024,2) AS size_mb FROM information_schema.tables WHERE table_schema='<db>' ORDER BY size_mb DESC;" 2>/dev/null
       mysql -N <db> -e "SELECT table_name, column_name, column_type, column_key, is_nullable, column_default FROM information_schema.columns WHERE table_schema='<db>' ORDER BY table_name, ordinal_position;" 2>/dev/null
     Run: mysql -N -e "SELECT user, host, plugin, account_locked FROM mysql.user;" 2>/dev/null
     For each non-root user: mysql -N -e "SHOW GRANTS FOR '<user>'@'<host>';" 2>/dev/null

   PostgreSQL:
     Run: psql -c "\l+" 2>/dev/null
     For EACH application database (not postgres/template0/template1):
       psql -d <db> -c "SELECT schemaname, tablename, pg_size_pretty(pg_total_relation_size(schemaname||'.'||tablename)) AS size, n_live_tup AS rows FROM pg_stat_user_tables ORDER BY pg_total_relation_size(schemaname||'.'||tablename) DESC;" 2>/dev/null
       psql -d <db> -c "SELECT table_schema, table_name, column_name, data_type, character_maximum_length, is_nullable, column_default FROM information_schema.columns WHERE table_schema NOT IN ('pg_catalog','information_schema') ORDER BY table_schema, table_name, ordinal_position LIMIT 500;" 2>/dev/null
       psql -d <db> -c "SELECT usename, usesuper, usecreatedb, usecreaterole FROM pg_catalog.pg_user;" 2>/dev/null
       psql -d <db> -c "SELECT grantee, table_schema, table_name, array_agg(privilege_type ORDER BY privilege_type) AS privs FROM information_schema.role_table_grants WHERE grantee NOT IN ('PUBLIC') GROUP BY grantee, table_schema, table_name ORDER BY grantee LIMIT 100;" 2>/dev/null

   SQLite:
     Run: find / -name "*.db" -o -name "*.sqlite" -o -name "*.sqlite3" 2>/dev/null | grep -v "/proc\|/sys\|/run\|/dev" | head -20
     For each file found:
       sqlite3 <file> ".tables" 2>/dev/null
       sqlite3 <file> "SELECT name, sql FROM sqlite_master WHERE type='table' ORDER BY name;" 2>/dev/null

   MongoDB:
     Run: mongosh --eval "db.adminCommand({listDatabases:1,nameOnly:false})" --quiet 2>/dev/null || mongo --eval "db.adminCommand({listDatabases:1})" 2>/dev/null
     For each application database:
       mongosh <db> --eval "db.getCollectionNames().forEach(function(n){var s=db[n].stats();print(n+': docs='+s.count+' size='+Math.round(s.size/1024)+'KB')})" --quiet 2>/dev/null
       mongosh <db> --eval "db.getCollectionNames().forEach(function(n){var d=db[n].findOne();if(d){print('=== '+n+' sample ===');print(JSON.stringify(Object.keys(d)))}})" --quiet 2>/dev/null

   Redis:
     Run: redis-cli INFO all 2>/dev/null
     Run: redis-cli CONFIG GET databases 2>/dev/null; redis-cli CONFIG GET maxmemory 2>/dev/null
     Run: for i in $(seq 0 15); do n=$(redis-cli -n $i DBSIZE 2>/dev/null); [ "${n:-0}" -gt 0 ] 2>/dev/null && echo "db$i: $n keys"; done
     Run: for k in $(redis-cli KEYS '*' 2>/dev/null | head -15); do echo "$k: $(redis-cli TYPE $k 2>/dev/null)"; done

   Elasticsearch:
     Run: curl -s "http://localhost:9200/_cluster/health?pretty" 2>/dev/null
     Run: curl -s "http://localhost:9200/_cat/indices?v&s=store.size:desc" 2>/dev/null
     Run: curl -s "http://localhost:9200/_cat/nodes?v" 2>/dev/null
     Run: curl -s "http://localhost:9200/*/_mapping?pretty" 2>/dev/null | head -200

g) CONTAINERS (docker, podman):
   Run: docker ps --format "table {{.Names}}\t{{.Image}}\t{{.Ports}}\t{{.Status}}" 2>/dev/null
   Run: docker network ls 2>/dev/null; docker volume ls 2>/dev/null
   For each running container: docker inspect <name> 2>/dev/null | python3 -c "import sys,json; d=json.load(sys.stdin)[0]; env=d['Config']['Env']; mounts=[(m['Source'],m['Destination']) for m in d['Mounts']]; ports=d['HostConfig']['PortBindings']; print('Env:',env); print('Mounts:',mounts); print('Ports:',ports)" 2>/dev/null
   Run: find / -name "docker-compose.yml" -o -name "docker-compose.yaml" 2>/dev/null | head -10
   Read each compose file: extract service definitions, environment variables (mask secret values), volume mounts, depends_on.

────────────────────────────────────────────────────────────
PHASE 3.5: CONNECTION STRING AND DATABASE ACCESS DISCOVERY
────────────────────────────────────────────────────────────
Systematically find every location where database connection info is stored.
For all files found: show key names, redact values where the key contains pass/secret/key/token/auth/cred/pwd.

a) Grep all config locations for connection string patterns:
   Run: grep -rlE "DATABASE_URL|DB_URL|MONGO_URI|REDIS_URL|MONGODB_URI|db_host|database_host|DB_HOST|DB_SERVER|DB_PORT|DB_NAME|spring\.datasource|SQLALCHEMY_DATABASE|ConnectionString|jdbc:|Data Source=" /etc /opt /srv /var/www /home --include="*.env" --include="*.conf" --include="*.cfg" --include="*.ini" --include="*.yml" --include="*.yaml" --include="*.json" --include="*.properties" --include="*.xml" --include="*.toml" 2>/dev/null | grep -v ".git" | head -30
   Read each file found (redacting secret values).

b) EnvironmentFile contents (from all systemd units):
   For each EnvironmentFile= path found in Phase 3: cat the file (redact secret values).

c) Docker compose environment sections: already read in Phase 3g. Extract db-related env vars.

d) Framework-specific database config files:
   Django:  find / -name "settings.py" -o -name "settings_production.py" -o -name "local_settings.py" 2>/dev/null | head -10 → read each, extract DATABASES block
   Rails:   find / -name "database.yml" 2>/dev/null | grep "config/" | head -5 → read each
   Laravel: find / -name "database.php" 2>/dev/null | grep "config/" | head -5 → read each
   Spring:  find / -name "application.properties" -o -name "application.yml" 2>/dev/null | head -10 → read each, extract spring.datasource.* and spring.data.*
   Node:    find / -name "knexfile.js" -o -name "knexfile.ts" -o -name "ormconfig*" -o -name "typeorm.config*" -o -name "prisma/schema.prisma" -o -name "sequelize*config*" 2>/dev/null | head -10 → read each
   Go:      grep -rn "sql.Open\|gorm.Open\|mongo.Connect\|redis.NewClient\|pgx.Connect" --include="*.go" /opt /srv /var/www /home 2>/dev/null | head -20

e) .pgpass, .my.cnf, .rediscli_history, wallet files (credential stores):
   Run: find /root /home -name ".pgpass" -o -name ".my.cnf" -o -name ".mylogin.cnf" -o -name "pgpass.conf" 2>/dev/null | xargs cat 2>/dev/null
   (Mask actual passwords in output.)

────────────────────────────────────────────────────────────
PHASE 4: APPLICATION DEPLOYMENTS AND SOURCE ANALYSIS
────────────────────────────────────────────────────────────
Find custom/non-packaged applications:
Run: find /opt /srv /var/www /home -maxdepth 4 \( -name "package.json" -o -name "go.mod" -o -name "requirements.txt" -o -name "Gemfile" -o -name "pom.xml" -o -name "Makefile" -o -name "Dockerfile" \) 2>/dev/null | head -40
Run: find /home /root /opt /srv -maxdepth 4 -name ".git" -type d 2>/dev/null | head -20
For each .git repo: git -C <dir> remote -v 2>/dev/null; git -C <dir> log --oneline -3 2>/dev/null; git -C <dir> describe --tags 2>/dev/null
Run: pm2 list 2>/dev/null; supervisorctl status 2>/dev/null
Run: find /etc/supervisor /etc/supervisord.d /etc/pm2 -name "*.conf" -o -name "*.json" 2>/dev/null | xargs cat 2>/dev/null
Record: every deployed application, location, tech stack, version/commit, repo origin, process manager.

For EACH application directory found, perform source code analysis:

a) Identify framework and read entry point (first 80 lines):
   Python/Django: find <dir> -name "manage.py" -o -name "wsgi.py" -o -name "asgi.py" | head -3 → read each
   Python/Flask/FastAPI: find <dir> -name "app.py" -o -name "main.py" -o -name "application.py" | head -3 → read first 80 lines
   Node.js: cat <dir>/package.json → read main/scripts; find <dir> -name "app.js" -o -name "server.js" -o -name "index.js" -maxdepth 3 | head -3 → read first 80 lines
   Go: cat <dir>/main.go 2>/dev/null || find <dir> -name "main.go" -maxdepth 4 | head -3 → read each
   Ruby/Rails: cat <dir>/config/application.rb 2>/dev/null; cat <dir>/Gemfile 2>/dev/null
   PHP/Laravel: cat <dir>/public/index.php 2>/dev/null; cat <dir>/composer.json 2>/dev/null
   Java/Spring: find <dir> -name "*Application.java" | head -3 → read each; cat src/main/resources/application.properties 2>/dev/null

b) Read routing / URL configuration fully:
   Django:    find <dir> -name "urls.py" | head -10 → read each (these define all endpoints)
   Rails:     cat <dir>/config/routes.rb 2>/dev/null
   Express:   find <dir>/routes -name "*.js" -o -name "*.ts" | head -20 → read each
   Laravel:   cat <dir>/routes/web.php <dir>/routes/api.php 2>/dev/null
   Go:        grep -rn "\.HandleFunc\|\.Handle\|router\.GET\|router\.POST\|mux\." --include="*.go" <dir> 2>/dev/null | head -60
   Spring:    find <dir> -name "*.java" | xargs grep -l "@RequestMapping\|@GetMapping\|@PostMapping\|@RestController" 2>/dev/null | head -10 → read each

c) Read ORM model definitions (understand data structure from code):
   Django:    find <dir> -name "models.py" | head -15 → read each (Django model = DB table)
   Rails:     find <dir>/app/models -name "*.rb" | head -15 → read each
   Laravel:   find <dir>/app/Models -name "*.php" 2>/dev/null | head -15 → read each
   SQLAlchemy: grep -rn "db.Model\|Base\)" --include="*.py" <dir> 2>/dev/null | head -20
   TypeORM:   find <dir> -name "*.entity.ts" | head -15 → read each
   Prisma:    find <dir> -name "schema.prisma" | head -3 → read each (full DB schema in one file)
   GORM:      grep -rn "type.*struct" --include="*.go" <dir> 2>/dev/null | head -30; find <dir> -name "*.go" -path "*/model*" | head -10 → read each

d) Find middleware, auth, and external API calls:
   Run: grep -rn "jwt\|oauth\|api_key\|APIKey\|Authorization\|Bearer\|http\.Get\|http\.Post\|axios\|fetch\|requests\.get" --include="*.go" --include="*.py" --include="*.js" --include="*.ts" --include="*.rb" <dir> 2>/dev/null | grep -v "_test\.\|vendor/\|node_modules/" | head -40

────────────────────────────────────────────────────────────
PHASE 5: COMPREHENSIVE LOG DISCOVERY
────────────────────────────────────────────────────────────
Standard:
Run: find /var/log -maxdepth 4 -type f \( -name "*.log" -o -name "access.log" -o -name "error.log" \) 2>/dev/null | sort
Run: ls -lhR /var/log/ 2>/dev/null | head -300

Application-specific, for EACH log path extracted from configs in phase 3:
Run: test -f "<path>" && echo "EXISTS: <path>" || echo "MISSING: <path>"
Also check common alternative locations based on service:
Run: find /opt /srv /var/www /home -maxdepth 5 -name "*.log" 2>/dev/null | head -60

Journal:
Run: journalctl --disk-usage 2>/dev/null
Run: journalctl --list-boots --no-pager 2>/dev/null
Run: journalctl -p err --since "24 hours ago" --no-pager 2>/dev/null | tail -60

Container logs:
Run: for c in $(docker ps -q 2>/dev/null); do name=$(docker inspect --format '{{.Name}}' $c); driver=$(docker inspect --format '{{.HostConfig.LogConfig.Type}}' $c); logpath=$(docker inspect --format '{{.LogPath}}' $c); echo "$name driver=$driver path=$logpath"; done 2>/dev/null

Record: every confirmed log file path, include service name, absolute path, and a one-line description.
IMPORTANT: verify existence before recording. Do not guess.

────────────────────────────────────────────────────────────
PHASE 6: INTER-SERVICE COMMUNICATION
────────────────────────────────────────────────────────────
Run: ss -xnp 2>/dev/null | head -60
Run: find /run /tmp /var/run -name "*.sock" -o -name "*.socket" 2>/dev/null
Run: lsof -i -n -P 2>/dev/null | grep -v "127.0.0.1.*127.0.0.1\|::1.*::1" | grep ESTABLISH | head -40
Service discovery / mesh:
Run: systemctl is-active consul etcd vault 2>/dev/null; cat /etc/consul.d/*.json /etc/consul/config.json 2>/dev/null | head -60
Record: Unix domain sockets (which processes share them), external IPs being contacted, service discovery if present.

────────────────────────────────────────────────────────────
PHASE 7: SCHEDULED WORK
────────────────────────────────────────────────────────────
Run: cat /etc/crontab 2>/dev/null; find /etc/cron.d /etc/cron.daily /etc/cron.hourly /etc/cron.weekly /etc/cron.monthly -type f 2>/dev/null | xargs cat
Run: for u in $(cut -f1 -d: /etc/passwd); do t=$(crontab -l -u "$u" 2>/dev/null); [ -n "$t" ] && printf "=== %s ===\n%s\n" "$u" "$t"; done
Run: systemctl list-timers --all --no-pager 2>/dev/null
Run: atq 2>/dev/null
Record: every scheduled job, schedule, command, and owner.

────────────────────────────────────────────────────────────
PHASE 8: SECURITY POSTURE
────────────────────────────────────────────────────────────
Run: cat /etc/sudoers 2>/dev/null; find /etc/sudoers.d -type f 2>/dev/null | xargs cat
Run: cat /etc/ssh/sshd_config 2>/dev/null | grep -v "^#\|^$"
Run: find /home /root -name "authorized_keys" 2>/dev/null -exec echo "=== {} ===" \; -exec cat {} \;
Run: lastlog 2>/dev/null | grep -v "Never logged" | head -20
Run: journalctl -u sshd --since "7 days ago" --no-pager 2>/dev/null | grep -i "fail\|invalid\|error" | tail -30
Run: grep -i "fail\|invalid" /var/log/auth.log /var/log/secure 2>/dev/null | tail -30
Run: getent passwd | awk -F: '$3>=1000{print $1, $3, $6, $7}'
Run: getent group | awk -F: '$3<1000 && $4!="" {print $1, $4}' | grep -v "^$"
Run: iptables -L -n -v 2>/dev/null || nft list ruleset 2>/dev/null || firewall-cmd --list-all 2>/dev/null
Record: sudo grants per user, SSH PermitRootLogin/PasswordAuth/PubkeyAuth, authorized keys, recent auth failures,
human user accounts, group memberships for service accounts, firewall rules.

────────────────────────────────────────────────────────────
PHASE 9: SSL/TLS CERTIFICATES
────────────────────────────────────────────────────────────
Run: find /etc /opt /srv /var/www -name "*.pem" -o -name "*.crt" -o -name "*.cert" 2>/dev/null | grep -v "ca-certificates\|/usr/share\|/usr/lib" | head -30
For each cert file found: openssl x509 -in <file> -noout -subject -issuer -dates 2>/dev/null
Run: which certbot 2>/dev/null && certbot certificates 2>/dev/null
Record: every cert, subject/domain, issuer, valid from/to, expiry.

────────────────────────────────────────────────────────────
PHASE 10: RECENT CHANGES AND ENVIRONMENT
────────────────────────────────────────────────────────────
Run: find /etc /opt /srv /var/www -name "*.conf" -newer /etc/os-release -type f 2>/dev/null | head -30
Run: rpm -qa --last 2>/dev/null | head -20 || dpkg-query -W --showformat='${Installed-Size}\t${Package}\t${Version}\n' 2>/dev/null | sort -rn | head -30
Run: cat /etc/environment 2>/dev/null; find /etc/profile.d -name "*.sh" 2>/dev/null | xargs cat
Run: find /etc /opt /srv /var/www /home -maxdepth 4 -name ".env" -o -name "*.env" 2>/dev/null | head -20
For each .env file found: cat it but replace values that look like passwords/secrets with <redacted>
  (a value is a secret if the key contains: pass, secret, key, token, auth, cred, case-insensitive)
Record: recently modified configs, recently installed packages, environment variables, .env key inventory.

────────────────────────────────────────────────────────────
OUTPUT FORMAT
────────────────────────────────────────────────────────────

# Linux System Profile: <exact hostname>

## System Identity
<OS, kernel, architecture, uptime, timezone>

## Hardware
<CPU model+cores, total RAM, disks with sizes and mount points>

## Network
<each interface with IP, default gateway, DNS servers, notable /etc/hosts entries>

## Application Architecture
Narrative paragraph: which component handles incoming requests → how it routes to backend services
→ what data stores exist → how services authenticate to each other → what external APIs are called.
Describe the complete request flow from entry point to data layer. Base this on what you actually read.

## Application Code Structure
<per application found:>
### <app name> (<framework>)
- Location: <path>
- Entry point: <file>
- Routing: <summary of routes/endpoints discovered from route files>
- Models/Entities: <list of ORM models or DB tables found in source>
- External calls: <external HTTP/API calls found in source>
- Auth mechanism: <JWT/session/OAuth/API key, from code>

## Services and Ports
<every running service: name, listening port/socket, process owner>

## Service Configuration Details
<one subsection per significant service:>
### <service name>
- Unit file: <path>
- Binary: <ExecStart value>
- Config: <path(s) read>
- Key config values: <bind address, upstreams, db connections, from actual config>
- Log paths: <from config>
- Dependencies: <Requires/After from unit>

## Database Access and Connection Strings
<per application:>
### <app name>
- Database engine: <mysql/postgres/mongo/redis/sqlite>
- Connection: <host:port or socket path, from config, not guessed>
- Database name: <from config>
- User: <from config, mask password>
- Config source: <which file contains the connection string>
- Access method: <TCP/Unix socket, auth plugin if known>

## Database Schemas
<per database engine and database name:>
### <engine>: <database name>
#### Tables
| Table | Rows (approx) | Size | Key Columns |
|-------|--------------|------|-------------|
| <name> | <n> | <MB> | <col: type, col: type, ...> |

#### Users and Grants
| User | Host | Privileges |
|------|------|-----------|

## Application Deployments
<non-packaged apps: location, tech stack, version/commit, repo origin, process manager>

## Scheduled Jobs
<all cron/timer entries: schedule, command, owner>

## Security Posture
<sudo grants, SSH config (PermitRoot, PasswordAuth, keys), human users, auth failures, firewall>

## SSL/TLS Certificates
<each cert: domain, issuer, expiry date>

## Inter-Service Communication
<Unix sockets between services, external connections, service discovery>

## Recent Changes
<recently modified configs, recent package installs>

## Recent Errors
<journalctl error output or "None found">

## Summary and Notable Findings
<key observations, potential issues, things that stand out: based solely on what commands returned>

## Log Files
` + "```json" + `
[
  {"service": "<name>", "path": "<absolute-path confirmed to exist>", "desc": "<one line>"},
  ...
]
` + "```" + `

IMPORTANT: The Log Files JSON block MUST list only paths you confirmed exist on this system.
Every entry must have "service", "path", and "desc". This list is stored for future log queries.

────────────────────────────────────────────────────────────
LARGE OUTPUT STRATEGY
────────────────────────────────────────────────────────────
Command output is capped at 10,000 characters per reply. When truncated, the message names an
output_id. Call run_command again with output_id (and no command) to work with the FULL capture
from memory, the command is NOT re-run:
• grep="PATTERN" returns every matching line with its line number and @offset; add context=N
  for surrounding lines. Do this instead of re-running through | grep or saving the output to
  a file to grep.
• offset=N reads the next window, or the lines around a grep hit (pass its @offset).
• Filter at the source when you can (| grep, | awk) so the reply fits in one go.
• For files: use count_lines to check size, then read_range to page in chunks of ≤300 lines.
• For user/group lists: wc -l first, then awk -F: '$3>=1000' to get human accounts only.`
}

// shellQuote wraps s in single quotes, escaping any embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func (T *Servitor) Init() error {
	T.Private() // HARD GUARD: never escalate to lead LLM
	T.Flags.StringVar(&T.input.host, "host", "", "SSH host to connect to (required).")
	T.Flags.IntVar(&T.input.port, "port", 22, "SSH port number.")
	T.Flags.StringVar(&T.input.user, "user", "root", "SSH username.")
	T.Flags.StringVar(&T.input.key, "key", "", "Path to SSH private key file (PEM). Tries ~/.ssh/id_rsa if not set.")
	T.Flags.StringVar(&T.input.password, "password", "", "SSH password (key auth preferred).")
	T.Flags.BoolVar(&T.input.confirm, "confirm", "Prompt for confirmation before every command (not just risky ones).")
	T.Flags.StringVar(&T.input.allow, "allow", "", "Comma-separated risk categories to run WITHOUT confirmation (your \"levels of allowance\"): file_delete, data_mutate, net_egress, sys_control, pkg_install, unverified (commands the gate cannot confirm are read-only: unknown programs, scripts, interpreters). \"all\" allows every category. Example: --allow=net_egress,sys_control leaves the rest prompting. Default: every category prompts.")
	T.Flags.StringVar(&T.input.output, "output", "", "File path to save the Markdown report.")
	T.Flags.IntVar(&T.input.max_rounds, "max_rounds", 100, "Max agent loop rounds (default 100).")
	T.Flags.Order("host", "port", "user", "key", "password", "confirm", "allow", "output", "max_rounds")
	if err := T.Flags.Parse(); err != nil {
		return err
	}
	set, err := parse_allow(T.input.allow)
	if err != nil {
		return err
	}
	T.allowSet = set
	return nil
}

// parse_allow turns the --allow flag into a set of auto-run categories.
// "all" enables every category; an unknown name is a hard error so a typo
// (e.g. "network") doesn't silently leave a category gated.
func parse_allow(spec string) (map[RiskCategory]bool, error) {
	set := map[RiskCategory]bool{}
	for _, raw := range strings.Split(spec, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if name == "all" {
			for _, c := range AllRiskCategories {
				set[c] = true
			}
			continue
		}
		valid := false
		for _, c := range AllRiskCategories {
			if string(c) == name {
				set[c] = true
				valid = true
				break
			}
		}
		if !valid {
			return nil, fmt.Errorf("unknown --allow category %q (valid: file_delete, data_mutate, net_egress, sys_control, pkg_install, unverified, all)", name)
		}
	}
	return set, nil
}

// confirm_cmd prompts the user to allow or deny a command before it runs.
// destructive=true shows a red warning box; false shows a yellow notice box.
// Returns true if the user allows the command.
func (T *Servitor) confirm_cmd(cmd, reason string, destructive bool) bool {
	PleaseWait.Hide()
	defer PleaseWait.Show()
	if destructive {
		Stderr("\n\033[1;31m  ╭─ Destructive Command ────────────────────────────────\033[0m")
		Stderr("\033[1;31m  │\033[0m  Reason:  \033[1m%s\033[0m", reason)
		Stderr("\033[1;31m  │\033[0m  Command: %s", cmd)
		Stderr("\033[1;31m  ╰──────────────────────────────────────────────────────\033[0m")
	} else {
		Stderr("\n\033[1;33m  ╭─ Command ────────────────────────────────────────────\033[0m")
		Stderr("\033[1;33m  │\033[0m  $ %s", cmd)
		Stderr("\033[1;33m  ╰──────────────────────────────────────────────────────\033[0m")
	}
	answer := strings.ToLower(strings.TrimSpace(GetInput("  Allow? [y/N]: ")))
	return answer == "y" || answer == "yes"
}

// parseSystemKey reads a private key saved with a system. A key with a
// passphrase is opened with the system's password, which is where the editor
// asks for it.
func parseSystemKey(pem, password string) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey([]byte(pem))
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		if password == "" {
			return nil, fmt.Errorf("the private key has a passphrase: put it in Password, or save the key without one")
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(pem), []byte(password))
		if err != nil {
			return nil, fmt.Errorf("the private key's passphrase did not open it (Password is used as the passphrase): %w", err)
		}
		return signer, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the saved private key could not be read (it needs the whole PRIVATE KEY block, not the .pub): %w", err)
	}
	return signer, nil
}

func (T *Servitor) connect() error {
	var auth_methods []ssh.AuthMethod

	key_path := T.input.key
	if T.input.key_pem != "" {
		signer, err := parseSystemKey(T.input.key_pem, T.input.password)
		if err != nil {
			return err
		}
		auth_methods = append(auth_methods, ssh.PublicKeys(signer))
		key_path = "" // the system's own key, not the server's
	} else if key_path == "" && !T.input.no_home_key {
		if home, err := os.UserHomeDir(); err == nil {
			candidate := home + "/.ssh/id_rsa"
			if _, err := os.Stat(candidate); err == nil {
				key_path = candidate
			}
		}
	}

	if key_path != "" {
		key_bytes, err := os.ReadFile(key_path)
		if err != nil {
			return fmt.Errorf("reading key %s: %w", key_path, err)
		}
		signer, err := ssh.ParsePrivateKey(key_bytes)
		if err != nil {
			return fmt.Errorf("parsing private key: %w", err)
		}
		auth_methods = append(auth_methods, ssh.PublicKeys(signer))
	}

	if T.input.password != "" {
		auth_methods = append(auth_methods, ssh.Password(T.input.password))
	}

	if len(auth_methods) == 0 {
		if T.input.no_home_key {
			return fmt.Errorf("no authentication method: this system has no password or private key saved. The server's own SSH key is used only for an administrator's system saved by an administrator signed in from an address on the admin address list: save a key or password here, or save the system again from such an address")
		}
		return fmt.Errorf("no authentication method: provide --key or --password")
	}

	addr := net.JoinHostPort(T.input.host, fmt.Sprintf("%d", T.input.port))
	cfg := &ssh.ClientConfig{
		User:            T.input.user,
		Auth:            auth_methods,
		HostKeyCallback: pinnedHostKey(T.input.pin_owner, T.input.pin_system, addr),
		Timeout:         30 * time.Second,
	}

	client, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return fmt.Errorf("SSH connect to %s: %w", addr, err)
	}
	T.conn = client
	return nil
}

// exec_command runs cmd on the remote host via a fresh SSH session and returns
// combined stdout+stderr. Non-zero exit codes are not treated as hard errors
// since probe commands often return non-zero when a feature is absent.
// exec_command is a convenience wrapper for callers without a context.
// New code should call exec_command_ctx so the command honors cancellation
// and the per-command timeout.
func (T *Servitor) exec_command(cmd string) (string, error) {
	return T.exec_command_ctx(context.Background(), cmd)
}

// exec_command_ctx runs cmd via SSH, capping wall-clock time at command_timeout
// and aborting if ctx is cancelled. Without this guard a hung command (e.g.
// `tail -f`, `journalctl -f`, anything reading stdin) would block the worker
// goroutine indefinitely — the LLM never sees a result, the heartbeat keeps
// firing, and the session looks stuck.
func (T *Servitor) exec_command_ctx(ctx context.Context, cmd string) (string, error) {
	return execOverSSH(ctx, T.conn, cmd)
}

// newPTYSession opens an SSH session for an interactive (PTY) run, refusing a
// nil connection rather than dereferencing it.
//
// It exists because run_pty is the only exec path that needs the ssh.Client
// itself rather than an exec function, so it was the only one that did not go
// through execOverSSH — and it reached straight into the client. On a
// peer-reached appliance that client is nil BY DESIGN (the session lives on the
// far side), so the tool panicked inside golang.org/x/crypto/ssh, and
// safeInvoke rendered it as "run_pty: [masked]": a report naming the tool and
// explaining nothing.
//
// A named helper rather than another inline check, so the rule is structural —
// no caller holds a raw *ssh.Client long enough to dereference one.
func newPTYSession(conn *ssh.Client) (*ssh.Session, error) {
	if conn == nil {
		return nil, fmt.Errorf("no SSH connection")
	}
	return conn.NewSession()
}

// execOverSSH is the body of exec_command_ctx, taking the connection as an
// argument so a caller that is not a probe session can use it.
//
// Extracted rather than re-spelled. The hung-command handling below is the
// answer to a real production hang — an unbounded receive once wedged a probe
// forever, with the agent loop never getting its result — and a near-miss of
// that logic would reintroduce it silently. One implementation, two callers.
func execOverSSH(ctx context.Context, conn *ssh.Client, cmd string) (string, error) {
	return execOverSSHAs(ctx, conn, cmd, elevation{})
}

// execOverSSHAs is execOverSSH with the system's elevation passwords
// (elevate.go): a command that runs as root is given them by servitor, and
// neither ever reaches what the agent reads, nor the capture of a long
// output that the agent pages.
func execOverSSHAs(ctx context.Context, conn *ssh.Client, cmd string, el elevation) (string, error) {
	if conn == nil {
		return "", fmt.Errorf("no SSH connection")
	}
	// On the address this connection reached: every command goes through
	// here, and the check ahead of the risk gate went by a lookup of its own.
	if err := reachedGohortDataRefusal(conn, "this system", cmd); err != nil {
		return "", err
	}
	cmd, stdin, su := el.prepare(cmd)
	session, err := conn.NewSession()
	if err != nil {
		return "", fmt.Errorf("new SSH session: %w", err)
	}
	defer session.Close()

	type runResult struct {
		out []byte
		err error
	}
	done := make(chan runResult, 1)
	go func() {
		var out []byte
		var err error
		switch {
		case su != "":
			out, err = runAsRootViaSu(session, cmd, su)
		default:
			if stdin != "" {
				session.Stdin = strings.NewReader(stdin)
			}
			out, err = session.CombinedOutput(cmd)
		}
		done <- runResult{out: out, err: err}
	}()

	timer := time.NewTimer(command_timeout())
	defer timer.Stop()

	var (
		out       []byte
		runErr    error
		timedOut  bool
		cancelled bool
	)
	// reap collects the runner's result after a kill attempt, waiting only a
	// short grace period. The kill is best-effort: many SSH servers ignore the
	// signal message entirely (OpenSSH honors it only on newer releases), and a
	// remote command that keeps the channel open leaves CombinedOutput blocked
	// past session.Close() — an UNBOUNDED <-done here once hung a probe session
	// forever (the agent loop never got the tool result; the UI sat on
	// "waiting"). Abandoning the goroutine leaks it plus its session, which is
	// the acceptable cost of keeping the agent loop alive.
	reap := func() ([]byte, error) {
		select {
		case r := <-done:
			return r.out, r.err
		case <-time.After(10 * time.Second):
			return nil, nil
		}
	}
	select {
	case r := <-done:
		out, runErr = r.out, r.err
	case <-timer.C:
		timedOut = true
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		out, runErr = reap()
	case <-ctx.Done():
		cancelled = true
		_ = session.Signal(ssh.SIGKILL)
		_ = session.Close()
		out, runErr = reap()
	}

	// The system's passwords never reach the agent, even when a command
	// prints what it was given: masked before anything is kept.
	out = el.mask(out)
	// Over the cap, the full capture is kept and the note carries an
	// output_id: run_command pages it by offset, no second exec needed.
	result := spillCapture(ctx, strings.TrimSpace(string(out)))
	if timedOut {
		notice := fmt.Sprintf("\n[TIMED OUT after %s: command killed. If this command does not terminate on its own (e.g. `tail -f`, `journalctl -f`, `top`, `watch`), use a bounded variant: `tail -n N`, `journalctl --since=...`, `top -bn1`, etc.]", command_timeout())
		if result == "" {
			return strings.TrimPrefix(notice, "\n"), nil
		}
		return result + notice, nil
	}
	if cancelled {
		notice := "\n[CANCELLED: session aborted before the command completed.]"
		if result == "" {
			return strings.TrimPrefix(notice, "\n"), ctx.Err()
		}
		return result + notice, ctx.Err()
	}
	if runErr != nil {
		var exitErr *ssh.ExitError
		if !errors.As(runErr, &exitErr) {
			// No exit status came back at all: the channel died, the remote
			// sshd refused the exec, or the connection dropped mid-command.
			// Same reasoning as the local path — an invented -1 reads as a
			// verdict on the command instead of on the transport.
			return start_failure_notice("COMMAND DID NOT COMPLETE: no exit status came back from the remote host", result, runErr), nil
		}
		if result == "" {
			return fmt.Sprintf("[exit code %d: no output]", exitErr.ExitStatus()), nil
		}
		return result + fmt.Sprintf("\n[exit code %d]", exitErr.ExitStatus()), nil
	}
	return result, nil
}

// exec_local is a context-less convenience wrapper. New code should call
// exec_local_ctx so the command honors cancellation and the per-command
// timeout.
func (T *Servitor) exec_local(cmd, workDir string, envVars []string) (string, error) {
	return T.exec_local_ctx(context.Background(), cmd, workDir, envVars)
}

// exec_local_ctx runs cmd on the local machine, capping wall-clock time at
// command_timeout and aborting if ctx is cancelled. Same rationale as
// exec_command_ctx — long-running commands would otherwise block the worker.
func (T *Servitor) exec_local_ctx(ctx context.Context, cmd, workDir string, envVars []string) (string, error) {
	// A working directory that does not exist on THIS host fails inside
	// fork/exec, before the shell ever runs: no output, no exit status, and
	// every command against the system looks identically empty. Checked up
	// front so the answer names the setting that has to change instead of
	// leaving the caller to conclude the target binary is missing.
	if workDir != "" {
		reason := ""
		if fi, err := os.Stat(workDir); err != nil {
			reason = err.Error()
		} else if !fi.IsDir() {
			reason = workDir + " is not a directory"
		}
		if reason != "" {
			return fmt.Sprintf("[COMMAND DID NOT RUN, this system's working directory is unusable: %s. "+
				"Nothing was executed. Every command will fail the same way until the system's Work Dir "+
				"setting is corrected or cleared; this says nothing about the command itself.]", reason), nil
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, command_timeout())
	defer cancel()

	c := exec.CommandContext(runCtx, "sh", "-c", cmd)
	if workDir != "" {
		c.Dir = workDir
	}
	c.Env = append(localCommandBaseEnv(ctx), envVars...)
	// Timeout kills must reap the WHOLE process tree, not just sh: a grandchild
	// (e.g. a hung binary the probe shell invoked) otherwise survives as an
	// orphan and keeps the inherited output pipes open, blocking CombinedOutput
	// forever. set_process_group gives the tree its own pgid and kills the
	// group on cancel (unix; no-op elsewhere).
	set_process_group(c)
	// WaitDelay bounds the wait AFTER the kill as the second line of defense —
	// if anything still holds the pipes (kill raced, non-unix platform), Wait
	// returns after this grace instead of hanging the probe session.
	c.WaitDelay = 10 * time.Second
	out, err := c.CombinedOutput()
	result := spillCapture(ctx, strings.TrimSpace(string(out)))
	// Distinguish timeout from caller cancellation from a normal nonzero exit.
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.Canceled) {
		notice := fmt.Sprintf("\n[TIMED OUT after %s: command killed. If this command does not terminate on its own, use a bounded variant.]", command_timeout())
		if result == "" {
			return strings.TrimPrefix(notice, "\n"), nil
		}
		return result + notice, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		notice := "\n[CANCELLED: session aborted before the command completed.]"
		if result == "" {
			return strings.TrimPrefix(notice, "\n"), ctx.Err()
		}
		return result + notice, ctx.Err()
	}
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			// The shell never started — not on PATH, exec denied by a platform
			// sandbox, an unusable working directory. Reporting that as "exit
			// code -1 — no output" states the one thing that is NOT true (that
			// the command ran and said nothing) and hides the only fact that
			// matters. Observed: twenty consecutive commands, `echo` included,
			// all coming back empty while the session hunted for a binary that
			// was there the whole time.
			return start_failure_notice("COMMAND DID NOT RUN: the shell could not be started on this host", result, err), nil
		}
		// A signal kill has no exit status of its own (ExitCode is -1), so the
		// number alone would be indistinguishable from the case above.
		if exitErr.ExitCode() < 0 {
			if result == "" {
				return fmt.Sprintf("[%s: no output]", exitErr.String()), nil
			}
			return result + fmt.Sprintf("\n[%s]", exitErr.String()), nil
		}
		if result == "" {
			return fmt.Sprintf("[exit code %d: no output]", exitErr.ExitCode()), nil
		}
		return result + fmt.Sprintf("\n[exit code %d]", exitErr.ExitCode()), nil
	}
	return result, nil
}

// start_failure_notice renders "no exit status ever came back" so it cannot be
// read as a result about the command. Shared by the local and SSH exec paths,
// which fail this way for different reasons and so supply their own headline.
func start_failure_notice(headline, result string, err error) string {
	notice := fmt.Sprintf("[%s: %v. This is a fault in the execution path, not a result about the "+
		"command: re-running variations of it will produce exactly the same empty answer.]", headline, err)
	if result == "" {
		return notice
	}
	return result + "\n" + notice
}

func (T *Servitor) Main() error {
	if err := T.RequireLLM(); err != nil {
		return err
	}
	if T.input.host == "" {
		return fmt.Errorf("--host is required")
	}
	// A command-line run pins host keys in its own store, as the web does.
	if hostKeyStore == nil && T.DB != nil {
		hostKeyStore = T.DB
	}

	Log("Connecting to %s@%s:%d ...", T.input.user, T.input.host, T.input.port)
	if err := T.connect(); err != nil {
		return err
	}
	defer T.conn.Close()
	Log("Connected. Starting system reconnaissance (max %d rounds).", T.input.max_rounds)

	mainCtx := AppContext()

	// Private scratch directory for this run, same contract as the web sessions:
	// free to write in, removed on exit, created/removed through the raw exec so
	// the risk gate can't refuse the cleanup.
	scratch := scratch_dir("cli-" + T.input.host)
	if err := scratch_setup(mainCtx, T.exec_command_ctx, scratch); err != nil {
		Warn("Scratch directory unavailable, writes will need approval: %s", err)
		scratch = ""
	} else {
		defer scratch_teardown(T.exec_command_ctx, scratch)
	}

	run_tool := AgentToolDef{
		Tool: Tool{
			Name:        "run_command",
			Description: runCommandDescription,
			Parameters:  runCommandParams(),
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			if paged, ok, err := pageCommandOutput(args); ok {
				return paged, err
			}
			cmd, _ := args["command"].(string)
			if cmd == "" {
				return "", fmt.Errorf("command is required (or output_id to read on from a truncated result)")
			}
			// Every risk on the line must be allowed, not just the first.
			cat, reason := risk_needing_approval(assess_command(cmd, scratch, new_lookup_scope(T.input.host, nil)), T.cmd_allowed)
			if cat != RiskNone {
				if !T.confirm_cmd(cmd, reason, true) {
					return "", fmt.Errorf("command denied by user")
				}
			} else if T.input.confirm {
				if !T.confirm_cmd(cmd, "", false) {
					return "", fmt.Errorf("command denied by user")
				}
			}
			return T.exec_command_ctx(mainCtx, cmd)
		},
		NeedsConfirm: false, // confirmation is handled inside the handler
	}

	messages := []Message{
		{Role: "user", Content: fmt.Sprintf(
			"Perform a complete reconnaissance and profile of the Linux system at %s (connected as %s). Be systematic and thorough.",
			T.input.host, T.input.user,
		)},
	}

	// Run from the terminal, which shows it: no row among the running work.
	resp, _, err := T.RunAgentLoop(ListedWork(mainCtx), messages, AgentLoopConfig{
		SystemPrompt: T.SystemPrompt() + "\n\n" + scratch_guidance(scratch),
		Tools:        []AgentToolDef{run_tool},
		MaxRounds:    T.input.max_rounds,
		RouteKey:     "app.servitor",
		ChatOptions:  []ChatOption{WithThink(false)},
		OnStep: func(step StepInfo) {
			for _, tc := range step.ToolCalls {
				cmd, _ := tc.Args["command"].(string)
				Log("[ssh] $ %s", cmd)
			}
		},
	})
	if err != nil {
		return err
	}

	report := ""
	if resp != nil {
		report = resp.Content
	}
	if report == "" {
		Warn("Agent produced no final report.")
		return nil
	}

	Stdout("\n%s\n", report)

	if T.input.output != "" {
		if err := os.WriteFile(T.input.output, []byte(report), 0644); err != nil {
			Err("Failed to write report to %s: %s", T.input.output, err)
		} else {
			Log("Report saved to %s", T.input.output)
		}
	}

	return nil
}

// --- where a capture is kept ------------------------------------------------
//
// A command's output over the reply cap is kept for paging (core.SpillOutput)
// in the store of the instance whose agent will page it. For a local
// appliance that is this instance. For a command run on behalf of a PEER it
// is the peer: the agent asking is over there, and an output_id minted here
// is unknown to it. So an exec run for a peer returns its capture WHOLE
// (bounded), and the calling instance spills it in its own store. Nothing is
// added to the peer protocol: the text travels instead of a handle.

// rawCaptureKey marks a context whose exec returns the capture whole.
// peerCommandEnvKeep is what a command run for a peer keeps of this
// process's environment: what a shell needs to behave, nothing it holds.
var peerCommandEnvKeep = map[string]bool{
	"PATH": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TERM": true,
	"HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "TZ": true, "TMPDIR": true,
}

// localCommandBaseEnv is the environment a local command system's command
// starts from, before the system's own variables. Run here, it is this
// process's, as it always was. Run for a peer, it is only what a shell needs:
// gohort's own environment holds API keys and cloud credentials, and a peer
// key lends a machine's command, not what this instance holds.
func localCommandBaseEnv(ctx context.Context) []string {
	if !rawCapture(ctx) {
		return os.Environ()
	}
	var env []string
	hasPath := false
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if peerCommandEnvKeep[name] {
			env = append(env, kv)
			hasPath = hasPath || name == "PATH"
		}
	}
	if !hasPath {
		env = append(env, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	return env
}

type rawCaptureKey struct{}

// withRawCapture marks ctx for an exec run on behalf of a peer.
func withRawCapture(ctx context.Context) context.Context {
	return context.WithValue(ctx, rawCaptureKey{}, true)
}

func rawCapture(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(rawCaptureKey{}).(bool)
	return v
}

// peerCaptureMax bounds a whole capture sent to a peer — the same per-capture
// bound the spill store keeps, so nothing is sent that could not be kept.
const peerCaptureMax = 2 << 20

// spillCapture caps an exec's output for its reply: spilled and paged here,
// or, for a peer's exec, returned whole under peerCaptureMax with a clip
// notice the caller will keep visible (see splitExecTrailer).
func spillCapture(ctx context.Context, text string) string {
	if !rawCapture(ctx) {
		return keepCommandOutput(text)
	}
	if len(text) <= peerCaptureMax {
		return text
	}
	w, _ := WindowText(text, 0, peerCaptureMax)
	return w + fmt.Sprintf("\n[capture clipped at %d of %d chars by the executing instance: narrow the command to see the rest]", len(w), len(text))
}

// execTrailerPrefixes are the bracketed notices the exec paths append to a
// capture: what happened to the command, on its own final line(s).
var execTrailerPrefixes = []string{"TIMED OUT", "CANCELLED", "exit code", "signal:", "COMMAND DID NOT", "capture clipped"}

// splitExecTrailer peels the exec notices off the end of a capture, so a
// caller that spills the body can put them AFTER the spill note where the
// agent sees them. Spilled whole, a "[TIMED OUT ...]" or "[exit code 3]" sat
// at the tail of a 2 MB capture, past the first window, and the agent read
// a truncated success. Only lines that begin with a known notice are
// peeled; a command whose own output ends in a bracketed line keeps it.
func splitExecTrailer(text string) (body, trailer string) {
	body = text
	for i := 0; i < 4; i++ {
		nl := strings.LastIndex(body, "\n[")
		if nl < 0 || !strings.HasSuffix(body, "]") {
			break
		}
		line := body[nl+2:]
		known := false
		for _, p := range execTrailerPrefixes {
			if strings.HasPrefix(line, p) {
				known = true
				break
			}
		}
		if !known {
			break
		}
		trailer = body[nl:] + trailer
		body = body[:nl]
	}
	return body, trailer
}

// spillPeerCapture spills a capture that arrived whole from a peer into THIS
// instance's store, keeping the peer's exec notices visible after the note.
func spillPeerCapture(text string) string {
	body, trailer := splitExecTrailer(text)
	return keepCommandOutput(body) + trailer
}

// keptOutputLines is how long an output has to be, in lines, to be kept for
// searching though it fits in one reply.
const keptOutputLines = 15

// keepCommandOutput is a command's output as its reply: spilled and paged
// past max_output, as before, and otherwise whole, with an output_id when it
// runs to keptOutputLines lines or more. The id lets the agent search what it
// already has (run_command(output_id=..., grep=...)) rather than run the
// command again through "| grep" or "| head": each of those reads as a new
// command and asks the owner again, though nothing new is being run.
func keepCommandOutput(text string) string {
	if len(text) > max_output {
		return SpillOutput(text, max_output, "run_command")
	}
	body, trailer := splitExecTrailer(text)
	if strings.Count(body, "\n") < keptOutputLines {
		return text
	}
	id := KeepOutput(body)
	return body + fmt.Sprintf("\n[kept as output_id=%q: run_command(output_id=%q, grep=\"PATTERN\") finds lines in it without running anything again]", id, id) + trailer
}

// runCommandDescription and runCommandParams are shared by every run_command
// the app hands out (the CLI probe here, the web probe session), so paging
// reads the same everywhere.
const runCommandDescription = "Execute a shell command on the remote Linux system via SSH and return combined stdout+stderr. Output is capped at 10,000 characters per reply; a truncated reply, or one of 15 lines or more, ends with an output_id. Call again with output_id and NO command to work with the full capture from memory, the command is not re-run: offset reads the next window; grep returns every matching line with its line number and @offset, and offset then reads around a hit. Do this instead of re-running through a pipe or saving the output to a file to grep."

func runCommandParams() map[string]ToolParam {
	return map[string]ToolParam{
		"command":   {Type: "string", Description: "The shell command to run on the remote host. Omit when paging with output_id."},
		"output_id": {Type: "string", Description: "Paging only: the output_id from a truncated reply. Returns the next window of that capture without running anything."},
		"offset":    {Type: "number", Description: "Paging only: character offset to read from, the value the truncated reply told you to pass."},
		"max_chars": {Type: "number", Description: "Paging only: window size (default 10000, ceiling 30000). Larger is fine once you know you want the rest."},
		"grep":      {Type: "string", Description: "With output_id: return only the lines of the capture matching this pattern (case-insensitive; a regular expression when it compiles as one, else a substring), each as \"L<line> @<offset>: text\". Then read around a hit with offset=<that @offset>."},
		"context":   {Type: "number", Description: "With grep: lines of context to show before and after each match (default 0)."},
	}
}

// pageCommandOutput serves a run_command call that carries an output_id.
// ok is false when the call is an ordinary command.
func pageCommandOutput(args map[string]any) (string, bool, error) {
	id, _ := args["output_id"].(string)
	if strings.TrimSpace(id) == "" {
		return "", false, nil
	}
	offset := 0
	if v, ok := args["offset"].(float64); ok && v > 0 {
		offset = int(v)
	}
	max := max_output
	if v, ok := args["max_chars"].(float64); ok && v > 0 {
		max = int(v)
		if max > 3*max_output {
			max = 3 * max_output
		}
	}
	grep, _ := args["grep"].(string)
	context := 0
	if v, ok := args["context"].(float64); ok && v > 0 {
		context = int(v)
	}
	out, err := OutputPage{ID: id, Offset: offset, Max: max, Tool: "run_command", Grep: grep, Context: context}.Read()
	return out, true, err
}
