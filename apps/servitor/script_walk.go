package servitor

// scriptWalkPy is the walk script_gate.go runs with Python's own parser: it
// reads a script from stdin, never runs it, and prints what it does as JSON
// ({ok, why, actions: [{kind, target}]}). Anything it cannot follow makes the
// script unreadable rather than harmless.
const scriptWalkPy = `import ast, json, sys

def done(ok, why="", actions=()):
    sys.stdout.write(json.dumps({"ok": ok, "why": why, "actions": list(actions)}))
    sys.exit(0)

if sys.version_info < (3, 8):
    done(False, "the Python here is older than 3.8")

src = sys.stdin.read()
try:
    tree = ast.parse(src)
except Exception as e:
    done(False, "it does not parse as Python (%s)" % type(e).__name__)

class Unreadable(Exception):
    pass

# Modules whose use is ordinary computation, reading, or what the walk follows.
KNOWN = set("""__future__ abc argparse array ast base64 binascii bisect bz2 calendar cmath codecs collections
colorsys configparser contextlib copy csv dataclasses datetime decimal difflib email enum errno fnmatch fractions
functools gc getpass glob grp gzip hashlib heapq hmac html io ipaddress itertools json keyword locale logging lzma
math mimetypes numbers operator os pathlib platform pprint pwd queue random re resource sched secrets select shlex
shutil signal socket sqlite3 stat statistics string struct subprocess sys sysconfig tarfile tempfile textwrap
threading time timeit tomllib traceback types typing unicodedata uuid warnings xml zipfile zlib zoneinfo
concurrent asyncio urllib http requests httpx urllib3 smtplib ftplib paramiko telnetlib xmlrpc ssl poplib imaplib
pymysql MySQLdb mysql psycopg2 psycopg pg8000 yaml""".split())
# Modules that load or run code the walk cannot see.
UNSAFE = set("importlib ctypes cffi marshal pickle cPickle shelve dill code codeop runpy pty imp zipimport builtins".split())
NET = set("socket asyncio urllib http requests httpx urllib3 smtplib ftplib paramiko telnetlib xmlrpc ssl poplib imaplib".split())
DB = set("sqlite3 pymysql MySQLdb mysql psycopg2 psycopg pg8000".split())
DYNAMIC = set("exec eval compile __import__ execfile globals locals vars breakpoint getattr setattr delattr".split())
DUNDER = set("__builtins__ __dict__ __class__ __subclasses__ __globals__ __code__ __bases__ __mro__ __getattribute__ __loader__ __spec__".split())

actions = []
def act(kind, target=""):
    a = {"kind": kind, "target": target or ""}
    if a not in actions:
        actions.append(a)

alias = {}      # local name -> dotted module path
imported = set()
literals = {}   # name -> literal string, when every assignment is the same literal
nonlit = set()

def top(mod):
    return mod.split(".")[0]

def note_import(mod, name):
    t = top(mod)
    if t in UNSAFE:
        raise Unreadable("it imports %s, which loads or runs code the gate cannot see" % mod)
    if t not in KNOWN:
        raise Unreadable("it imports %s, which the gate does not know" % mod)
    imported.add(t)
    alias[name] = mod

def lit(n):
    """The node as a literal string, or None."""
    if isinstance(n, ast.Constant) and isinstance(n.value, str):
        return n.value
    if isinstance(n, ast.Name) and n.id in literals and n.id not in nonlit:
        return literals[n.id]
    if isinstance(n, ast.Call):
        f = dotted(n.func)
        if f in ("os.path.join", "posixpath.join") and n.args and not n.keywords:
            parts = [lit(a) for a in n.args]
            if all(p is not None for p in parts):
                out = parts[0]
                for p in parts[1:]:
                    out = p if p.startswith("/") else out.rstrip("/") + "/" + p
                return out
        if f in ("pathlib.Path", "pathlib.PurePath", "pathlib.PosixPath") and len(n.args) == 1 and not n.keywords:
            return lit(n.args[0])
        if f in ("os.path.expanduser", "os.path.abspath", "os.path.realpath", "str") and len(n.args) == 1:
            v = lit(n.args[0])
            return v if (v is not None and v.startswith("/")) else None
    if isinstance(n, ast.BinOp) and isinstance(n.op, ast.Div):
        a, b = lit(n.left), lit(n.right)
        if a is not None and b is not None:
            return b if b.startswith("/") else a.rstrip("/") + "/" + b
    if isinstance(n, ast.BinOp) and isinstance(n.op, ast.Add):
        a, b = lit(n.left), lit(n.right)
        if a is not None and b is not None:
            return a + b
    return None

def dotted(n):
    """A call's function as a dotted name through the import aliases, or ''."""
    parts = []
    while isinstance(n, ast.Attribute):
        parts.append(n.attr)
        n = n.value
    if isinstance(n, ast.Name):
        base = alias.get(n.id, n.id)
        return ".".join([base] + list(reversed(parts)))
    if isinstance(n, ast.Call):
        inner = dotted(n.func)
        if inner:
            return ".".join([inner + "()"] + list(reversed(parts)))
    return ""

def kw(call, name):
    for k in call.keywords:
        if k.arg == name:
            return k.value
    return None

def arg(call, i, name=None):
    if len(call.args) > i:
        return call.args[i]
    return kw(call, name) if name else None

def target_of(n):
    if n is None:
        return ""
    v = lit(n)
    return v if v is not None else ""

def command_text(n):
    v = lit(n)
    if v is not None:
        return v
    if isinstance(n, (ast.List, ast.Tuple)):
        parts = [lit(e) for e in n.elts]
        if parts and all(p is not None for p in parts):
            import shlex
            return " ".join(shlex.quote(p) for p in parts)
    return ""

def mode_writes(m):
    if m is None:
        return False
    v = lit(m)
    if v is None:
        return True
    return any(c in v for c in "wax+")

def url_host(s):
    for scheme in ("http://", "https://", "ftp://", "ws://", "wss://"):
        if s.startswith(scheme):
            h = s[len(scheme):].split("/")[0].split("?")[0]
            if "@" in h:
                h = h.split("@")[-1]
            return h.split(":")[0]
    return None

# First pass: imports and simple literal assignments.
def first_pass():
  for node in ast.walk(tree):
    if isinstance(node, ast.Import):
        for a in node.names:
            if a.asname:
                note_import(a.name, a.asname)
            else:
                # "import os.path" binds os.
                note_import(a.name, a.name.split(".")[0])
                alias[a.name.split(".")[0]] = a.name.split(".")[0]
    elif isinstance(node, ast.ImportFrom):
        if node.level:
            raise Unreadable("it imports from a package beside it, which the gate cannot see")
        mod = node.module or ""
        for a in node.names:
            if a.name == "*":
                raise Unreadable("it imports everything from %s, which hides what its names are" % mod)
            note_import(mod, a.asname or a.name)
            alias[a.asname or a.name] = mod + "." + a.name
    elif isinstance(node, (ast.Assign, ast.AnnAssign)):
        targets = node.targets if isinstance(node, ast.Assign) else [node.target]
        for t in targets:
            # "rm = os.remove" or "x = os": the name stands for what it names.
            if isinstance(t, ast.Name) and isinstance(node.value, (ast.Name, ast.Attribute)):
                d = dotted(node.value)
                if d and top(d) in imported:
                    alias[t.id] = d
                    continue
            if isinstance(t, ast.Name):
                v = lit(node.value) if node.value is not None else None
                if v is None or (t.id in literals and literals[t.id] != v):
                    nonlit.add(t.id)
                else:
                    literals[t.id] = v
    elif isinstance(node, (ast.AugAssign, ast.For, ast.With, ast.NamedExpr)):
        for t in ast.walk(node.target if hasattr(node, "target") else node):
            if isinstance(t, ast.Name) and isinstance(t.ctx, ast.Store):
                nonlit.add(t.id)
    elif isinstance(node, ast.Global) or isinstance(node, ast.Nonlocal):
        for n in node.names:
            nonlit.add(n)

try:
    first_pass()
except Unreadable as e:
    done(False, str(e))

hosts = []
for node in ast.walk(tree):
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        h = url_host(node.value)
        if h and h not in hosts:
            hosts.append(h)

DELETE = {"os.remove", "os.unlink", "os.rmdir", "os.removedirs", "shutil.rmtree"}
WRITE1 = {"os.chmod", "os.chown", "os.lchown", "os.truncate", "os.utime", "os.mkdir", "os.makedirs", "os.mkfifo",
          "os.mknod", "shutil.chown", "shutil.make_archive", "logging.FileHandler", "logging.handlers.RotatingFileHandler"}
MOVE = {"shutil.move", "os.rename", "os.replace", "os.renames"}
COPY = {"shutil.copy", "shutil.copy2", "shutil.copyfile", "shutil.copytree", "shutil.copymode", "shutil.copystat",
        "os.symlink", "os.link"}
ALLOWED_NET = {"socket.gethostname", "socket.getfqdn"}
RUN = {"subprocess.run", "subprocess.call", "subprocess.check_call", "subprocess.check_output", "subprocess.Popen",
       "subprocess.getoutput", "subprocess.getstatusoutput", "os.system", "os.popen"}
EXECS = ("os.exec", "os.spawn", "os.posix_spawn", "os.fork", "os.forkpty")
KILL = {"os.kill", "os.killpg", "signal.pthread_kill"}
DEL_METHODS = {"unlink", "rmdir"}
WRITE_METHODS = {"write_text", "write_bytes", "touch", "mkdir", "chmod", "lchmod", "symlink_to", "hardlink_to",
                 "rename", "extractall", "extract"}
SQL_WRITE = ("insert", "update", "delete", "drop", "alter", "create", "truncate", "replace", "grant", "revoke",
             "rename", "merge", "attach", "vacuum", "pragma")

def sql_writes(s):
    import re
    for stmt in s.split(";"):
        w = re.sub(r"^\s*(--[^\n]*\n|/\*.*?\*/|\s)*", "", stmt, flags=re.S).split(None, 1)
        if w and w[0].lower() in SQL_WRITE:
            return True
        if w and w[0].lower() == "with" and re.search(r"\b(insert|update|delete)\b", stmt, re.I):
            return True
    return False

allowed_net_calls = [0]
called = set()
parent = {}
for node in ast.walk(tree):
    for ch in ast.iter_child_nodes(node):
        parent[id(ch)] = node
    if isinstance(node, ast.Call):
        called.add(id(node.func))
CALLS = {}
for _n in DELETE: CALLS[_n] = "delete"
for _n in WRITE1 | COPY | {"open", "io.open", "codecs.open", "os.open"}: CALLS[_n] = "write"
for _n in MOVE: CALLS[_n] = "delete"
for _n in RUN: CALLS[_n] = "run"
for _n in KILL: CALLS[_n] = "kill"
RISKY_ATTRS = DEL_METHODS | WRITE_METHODS | {"replace", "open", "execute", "executemany", "executescript", "system", "popen",
    "run", "call", "Popen", "check_output", "check_call", "kill", "remove", "rmtree", "rename", "unlink", "spawn", "modules"}
try:
    for node in ast.walk(tree):
        # A module handed on as a value (in a list, to a function) hides the
        # calls made through it.
        if isinstance(node, ast.Name) and isinstance(node.ctx, ast.Load) and node.id in alias and alias[node.id] == node.id:
            par = parent.get(id(node))
            if not (isinstance(par, ast.Attribute) and par.value is node):
                raise Unreadable("it passes the module %s around, which hides what is called through it" % node.id)
        if isinstance(node, ast.Attribute) and dotted(node) == "sys.modules":
            raise Unreadable("it reaches into sys.modules, which can run code the gate cannot see")
        # A file or command function named but not called here (passed to
        # map, stored) is the action with a target the walk cannot see.
        if isinstance(node, (ast.Name, ast.Attribute)) and isinstance(getattr(node, "ctx", None), ast.Load) and id(node) not in called:
            d = dotted(node)
            if d in CALLS:
                act(CALLS[d], "")
            elif isinstance(node, ast.Attribute) and node.attr in (DEL_METHODS | WRITE_METHODS) and not isinstance(parent.get(id(node)), ast.Attribute):
                act("delete" if node.attr in DEL_METHODS else "write", "")
        if isinstance(node, ast.Attribute) and node.attr in DUNDER:
            raise Unreadable("it reaches into %s, which can run code the gate cannot see" % node.attr)
        if isinstance(node, ast.Name) and node.id in DUNDER:
            raise Unreadable("it reaches into %s, which can run code the gate cannot see" % node.id)
        if not isinstance(node, ast.Call):
            continue
        f = dotted(node.func)
        name = node.func.id if isinstance(node.func, ast.Name) else ""
        if name in DYNAMIC and name not in alias:
            if name in ("getattr", "setattr", "delattr") and len(node.args) >= 2 and lit(node.args[1]) is not None:
                attr = lit(node.args[1])
                if attr.startswith("__") or attr in RISKY_ATTRS:
                    raise Unreadable("it looks up %s by name, which hides what it calls" % attr)
                if isinstance(node.args[0], ast.Name) and node.args[0].id in alias:
                    raise Unreadable("it looks up a name on %s, which hides what it calls" % node.args[0].id)
                continue
            raise Unreadable("it calls %s, which runs code the gate cannot see" % name)
        if f in ("open", "io.open", "codecs.open", "builtins.open", "os.open"):
            p = target_of(arg(node, 0, "file"))
            m = arg(node, 1, "mode") if f != "os.open" else arg(node, 1, "flags")
            if f == "os.open":
                act("write", p)
            elif m is None or not mode_writes(m):
                act("read", p)
            else:
                act("write", p)
        elif f in ("tarfile.open", "zipfile.ZipFile", "gzip.open", "bz2.open", "lzma.open"):
            p = target_of(arg(node, 0, "name"))
            m = arg(node, 1, "mode")
            act("write" if (m is not None and mode_writes(m)) else "read", p)
        elif f in DELETE:
            act("delete", target_of(arg(node, 0, "path")))
        elif f in WRITE1:
            act("write", target_of(arg(node, 0, "path")))
        elif f in MOVE:
            act("delete", target_of(arg(node, 0, "src")))
            act("write", target_of(arg(node, 1, "dst")))
        elif f in COPY:
            act("read", target_of(arg(node, 0, "src")))
            act("write", target_of(arg(node, 1, "dst")))
        elif f in RUN:
            c = arg(node, 0, "args")
            act("run", command_text(c) if c is not None else "")
        elif f.startswith(EXECS):
            raise Unreadable("it replaces itself with another program (%s)" % f)
        elif f in KILL:
            act("kill")
        elif f == "logging.basicConfig" and kw(node, "filename") is not None:
            act("write", target_of(kw(node, "filename")))
        elif f in ALLOWED_NET:
            allowed_net_calls[0] += 1
        elif top(f) in NET and top(f) in imported:
            act("net", hosts[0] if len(hosts) == 1 else "")
        elif isinstance(node.func, ast.Attribute):
            m = node.func.attr
            base = node.func.value
            if m in DEL_METHODS:
                act("delete", target_of(base))
            elif m in WRITE_METHODS:
                act("write", target_of(base) if m not in ("extractall", "extract") else "")
            elif m == "replace" and len(node.args) == 1 and not node.keywords:
                act("delete", target_of(base))
                act("write", target_of(node.args[0]))
            elif m == "open" and node.args and mode_writes(node.args[0]):
                act("write", target_of(base))
            elif m == "open" and kw(node, "mode") is not None and mode_writes(kw(node, "mode")):
                act("write", target_of(base))
            elif m in ("execute", "executemany", "executescript") and imported & DB:
                q = arg(node, 0)
                s = lit(q) if q is not None else None
                if s is None or sql_writes(s):
                    act("db_write")
except Unreadable as e:
    done(False, str(e))

# A network module used anywhere but the calls known to stay on this machine is
# a connection, even where the call is out of sight (passed along, aliased).
net_names = [n for n, m in alias.items() if top(m) in NET]
net_uses = sum(1 for node in ast.walk(tree) if isinstance(node, ast.Name) and node.id in net_names)
if net_uses > allowed_net_calls[0] and not any(a["kind"] == "net" for a in actions):
    act("net", hosts[0] if len(hosts) == 1 else "")
done(True, "", actions)
`
