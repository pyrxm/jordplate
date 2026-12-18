# jordplate


Render Jinja2 templates from HCL configuration. Templates use familiar Jinja2
syntax (loops, filters, includes); values are computed in HCL with locals,
functions, and Terraform-style `count` / `for_each` on template blocks.

![jordplate logo](./images/logo.png)


```hcl
locals {
  app_name    = "myservice"
  environment = env("DEPLOY_ENV", "dev")
  build_id    = exec("date", "+%Y%m%d-%H%M%S")
  image       = "registry.example.com/${local.app_name}:${local.build_id}"
}

template "deployment" {
  source      = "templates/deployment.yaml.j2"
  destination = "out/${local.environment}/deployment.yaml"
  values = {
    app_name    = local.app_name
    image       = local.image
    environment = local.environment
    replicas    = 3
  }
}
```

## Install

Pre-built binaries for Linux, macOS and Windows (amd64 / arm64) are published
on every tagged release: see the [releases page](../../releases). Download the
archive for your platform, extract `jordplate`, and put it on your `PATH`.

From source:

```sh
go install github.com/pyrxm/jordplate@latest
```

## Quick start

Create `jordplate.hcl`:

```hcl
locals {
  greeting = env("GREETING", "hello")
}

template "hello" {
  source      = "hello.j2"
  destination = "out/hello.txt"
  values = {
    greeting = local.greeting
    who      = "world"
  }
}
```

Create `hello.j2`:

```jinja2
{{ greeting }}, {{ who }}!
```

Render:

```sh
jordplate render --dry-run         # print to stdout
jordplate render                    # write out/hello.txt
GREETING=hi jordplate render        # override via env var
```

## Commands

### `render`

Renders every template block declared in the config file.

```
jordplate render [flags]

  -c, --config string    path to HCL configuration file (default "jordplate.hcl")
      --dry-run          print rendered output instead of writing files
      --allow-exec       allow exec() and pre_hook/post_hook blocks to run external commands
      --allow-net        allow url_get() to make HTTP requests
      --allow-any-path   allow template paths, includes and file functions to reach
                         outside the config file's directory
      --age-identity FILE
                         age identity file for decrypt() (key pairs); repeatable
      --age-passphrase-file FILE
                         file containing the passphrase for decrypt()
```

Source/destination paths in the config are resolved relative to the directory
of the HCL config file, and must stay inside it unless `--allow-any-path` is
passed. See [Security](#security).

### `fmt`

Rewrites HCL files to a canonical format (same engine as `terraform fmt`).

```
jordplate fmt [path...] [flags]

      --check       check if files are correctly formatted; exit 1 if any file would change
  -r, --recursive   recurse into subdirectories
```

Defaults to the current directory. With `--check`, lists files that would
change and exits non-zero — suitable for CI.

## Configuration reference

### `locals`

A single block declaring named values. Locals can reference each other in any
order, as `local.<name>`; a dependency-ordered evaluation resolves them. The
whole `local` object cannot be used inside `locals`, because jordplate could
not tell which locals it needs first.

```hcl
locals {
  name        = "svc"
  environment = env("DEPLOY_ENV", "dev")
  image       = "${local.name}:${local.environment}"   # references another local
}
```

### `template`

Each block produces one rendered file (or many, with `count` / `for_each`).

```hcl
template "name" {
  source      = "..."   # required: path to .j2 template
  destination = "..."   # required: output path
  values      = { ... } # optional: object whose keys become template variables (defaults to {})
  count       = N       # optional: produce N instances
  for_each    = MAP     # optional: produce one instance per key
  enabled     = true    # optional: render only when true (default: true)
}
```

`source` and `destination` are paths relative to the HCL config file's
directory. Both must resolve inside that directory (absolute paths, `..` and
symlinks that lead outside are rejected) unless `--allow-any-path` is passed.
Every template's paths are checked before any hook runs or any file is written,
and every template is rendered before any file is written, so a template error
leaves existing output untouched.

#### `count`

`count = N` produces N instances, up to 10,000. Inside the block,
`count.index` (0..N-1) is in scope for `source`, `destination`, `values`, and
`enabled`.

```hcl
template "shard" {
  count       = 3
  source      = "shard.j2"
  destination = "out/shard-${count.index}.yaml"
  values = {
    index = count.index
  }
}
```

#### `for_each`

`for_each = { ... }` produces one instance per map/object key. Inside the
block, `each.key` and `each.value` are in scope.

```hcl
template "region" {
  for_each = {
    us-east = { replicas = 3 }
    us-west = { replicas = 5 }
  }
  source      = "region.j2"
  destination = "out/${each.key}.yaml"
  values = {
    region   = each.key
    replicas = each.value.replicas
  }
}
```

`count` and `for_each` are mutually exclusive on the same block. `count = 0` or
`for_each = {}` produces no instances.

#### `enabled`

A boolean that controls whether the block is rendered (default `true`). Sees
the iteration context, so it can disable specific instances:

```hcl
template "shard" {
  count       = 3
  enabled     = count.index != 1   # skip shard[1]
  source      = "shard.j2"
  destination = "out/shard-${count.index}.yaml"
}
```

`enabled` is evaluated first. For a disabled instance, `source`,
`destination` and `values` are not evaluated at all, so they may reference
data that only enabled instances have (for example `each.value.namespaces`
when disabled entries omit it).

No two enabled templates may write the same `destination`; that is an error
rather than the last one silently winning. On macOS and Windows, whose
filesystems usually ignore letter case, `out/App.yaml` and `out/app.yaml`
count as the same destination.

### `pre_hook` / `post_hook`

External commands that run before (`pre_hook`) and after (`post_hook`) the
template-rendering pass. Useful for fetching inputs, formatting outputs, or
applying generated manifests.

Hooks run after the whole config has been evaluated, so `file()`, `tryfile()`
and the other functions in `locals` cannot see files a `pre_hook` writes: on a
clean checkout `file()` fails, and `tryfile()` returns its default or data left
by the previous run. Read fetched inputs from templates instead (as the
`source` or through `{% include %}`), which are read after the `pre_hook`s run.

```hcl
pre_hook "fetch_secrets" {
  command = ["sh", "./scripts/fetch.sh"]
}

post_hook "format" {
  command = ["terraform", "fmt", "-recursive", "out/"]
}

post_hook "apply" {
  command    = ["kubectl", "apply", "-f", "out/"]
  depends_on = ["format"]
}
```

- `command` is a list of strings: `[program, arg1, arg2, ...]`. No shell is
  involved unless you invoke one explicitly (`["sh", "-c", "..."]`).
- `depends_on` lists other hooks of the **same kind** (a `pre_hook` cannot
  depend on a `post_hook` and vice versa). Hooks run in dependency order;
  cycles are rejected at load time.
- Hooks see `local.*` and any other top-level evaluation context, so commands
  can be parameterised: `command = ["echo", local.app_name]`.
- Hook stdout/stderr are streamed live. Before each hook runs, only its name
  is printed (`running pre_hook 'fetch_secrets'`), not its command, since
  commands can carry secrets into CI logs. The first hook that exits non-zero
  aborts the run.
- Working directory is the directory containing the HCL config file.

**Execution gating**: hooks share the `--allow-exec` flag with the `exec()`
function. Without `--allow-exec`, hooks are skipped with a notice on stderr —
templates still render. With `--dry-run`, hooks are never executed; instead
`would run <kind> '<name>'` is printed for each. As in a real run, only the
name is shown, because commands can carry secrets into CI logs.

## Functions

### Environment, files, and execution

| Function | Description |
| --- | --- |
| `env(name)` / `env(name, default)` | Read environment variable |
| `file(path)` | Read file contents (errors if missing) |
| `tryfile(path, default)` | Read file contents, return default if missing |
| `fileexists(path)` | `true` if a regular file exists at `path` |
| `fileset(dir, pattern)` | Set of file paths matching `pattern` under `dir`. Supports `**` recursive globs. Symlinked files are listed; symlinked directories are not entered |
| `exec(cmd, args...)` | Run an external command in the config file's directory (like hooks) and return trimmed stdout. Disabled unless `--allow-exec` is passed |
| `url_get(url)` | HTTP GET, returns response body. 10 s timeout; a body over 10 MiB is an error. Disabled unless `--allow-net` is passed |
| `decrypt(ciphertext)` | Decrypt an ASCII-armored [age](https://age-encryption.org) value. Needs `--age-identity` or `--age-passphrase-file`; under `--dry-run` it returns `ENCRYPTED` instead. See [Encrypted values](#encrypted-values) |

`file`, `tryfile`, `fileexists` and `fileset` resolve relative paths against
the **working directory** (unlike template `source`/`destination`, which are
relative to the config file), and can only reach files inside the config
file's directory unless `--allow-any-path` is passed. Run `jordplate` from the
config directory to keep relative paths simple.

### Paths

| Function | Description |
| --- | --- |
| `abspath(path)` | Convert to an absolute path |
| `dirname(path)` | Directory portion of a path |
| `basename(path)` | Final element of a path |
| `pathexpand(path)` | Expand a leading `~` or `~/` to the user's home directory |

### Strings

| Function | Description |
| --- | --- |
| `upper(s)` / `lower(s)` / `trim(s)` | Case and whitespace |
| `split(sep, s)` / `join(sep, list)` | Split / join strings |
| `replace(s, search, replace)` | Substring replacement |
| `startswith(s, prefix)` / `endswith(s, suffix)` | Prefix / suffix tests |
| `trimprefix(s, prefix)` / `trimsuffix(s, suffix)` | Strip prefix / suffix |
| `format(spec, args...)` | `printf`-style formatting |
| `length(value)` | Length of string / list / map |

### Collections

| Function | Description |
| --- | --- |
| `keys(map)` / `values(map)` | Map key / value lists |
| `concat(lists...)` | Concatenate lists |
| `merge(maps...)` | Shallow merge of maps; later keys win |
| `deep_merge(opts?, maps...)` | Deep merge of maps. Optional **leading** object: `{ append_slices = true }` concatenates slices instead of overwriting; `{ merge_slice_items = true }` merges slice elements pairwise by index. Putting opts first lets callers expand a list with `...`, e.g. `deep_merge({ append_slices = true }, list_of_maps...)`. Backed by [`dario.cat/mergo`](https://github.com/darccio/mergo) |
| `compact(list)` | Remove empty strings from a list |
| `distinct(list)` | Remove duplicates from a list |
| `flatten(list)` | Flatten nested lists into a single list |
| `sort(list)` | Lexicographic sort of a string list |
| `range(start, limit, step?)` | Generate a list of numbers |
| `element(list, index)` | Element at the given numeric index |
| `index(list, value)` | First index where `value` appears in `list` (errors if absent) |
| `contains(list, value)` | `true` if `list` (or set) contains `value` |
| `lookup(map, key, default)` | Map value for `key`, or `default` if missing |
| `zipmap(keys, values)` | Build a map from parallel key/value lists |
| `transpose(map_of_lists)` | Swap keys and values in a map of string lists |
| `alltrue(list)` | `true` if every element is `true` or `"true"`; empty → `true` |
| `anytrue(list)` | `true` if any element is `true` or `"true"`; empty → `false` |
| `coalesce(args...)` | First argument that is neither null nor an empty string |
| `coalescelist(lists...)` | First non-empty list |

### Encoding & hashing

| Function | Description |
| --- | --- |
| `jsonencode(v)` / `jsondecode(s)` | JSON marshaling |
| `yamlencode(v)` / `yamldecode(s)` | YAML marshaling |
| `base64encode(s)` / `base64decode(s)` | Base64 round-trip |
| `urlencode(s)` | URL query escape |
| `md5(s)` / `sha1(s)` / `sha256(s)` / `sha512(s)` | Hex-encoded hashes |

### Control flow & introspection

| Function | Description |
| --- | --- |
| `try(expr, default)` | Return `expr`, or `default` if `expr` errors |
| `can(expr)` | `true` if `expr` evaluates without error |
| `type(value)` | Friendly name of the value's type |
| `get_platform()` | Host operating system (`linux`, `darwin`, `windows`, ...) |

## Templates

Templates use [gonja](https://github.com/nikolalohinski/gonja), a Go
implementation of Jinja2. The contents of `values` are exposed at the top
level of the template context, so `values = { name = "x" }` makes `{{ name }}`
available directly.

```jinja2
metadata:
  name: {{ name }}
  labels:
    {%- for k, v in tags.items() %}
    {{ k }}: {{ v }}
    {%- endfor %}
```

**Strict mode**: undefined variables raise a render error rather than silently
producing an empty string, so typos surface immediately at render time.

**Includes**: `{% include %}`, `{% import %}`, `{% from ... import %}` and
`{% extends %}` resolve relative to the including template and, like template
sources, must stay inside the config file's directory unless `--allow-any-path`
is passed.

## Encrypted values

Secrets can be committed encrypted with [age](https://age-encryption.org) and
decrypted only when jordplate renders, for example in a container entrypoint
that writes a config file for the application. The repository and the image
hold ciphertext; plaintext exists only in the rendered files. A runnable
example, with a throwaway demo key, is in
[`examples/encrypted`](examples/encrypted/jordplate.hcl).

Encrypt each value separately, in ASCII armor (`-a`), to the public key (or
with a passphrase, `-p`):

```sh
printf '%s' "$DB_PASSWORD" | age -a -r "$AGE_RECIPIENT"   # your public key, age1...
```

Use `printf '%s'`, not `echo`: `echo` adds a newline, and `decrypt()` returns
the plaintext exactly, newline included.

Keep the values in a YAML file as block scalars and decrypt them in a `for`
expression, or inline them with an indented heredoc:

```yaml
# secrets.yaml
db_password: |
  -----BEGIN AGE ENCRYPTED FILE-----
  YWdlLWVuY3J5cHRpb24ub3JnL3YxCi0+IFgyNTUxOSBmZ3R...
  -----END AGE ENCRYPTED FILE-----
```

```hcl
locals {
  secrets = { for k, v in yamldecode(file("secrets.yaml")) : k => decrypt(v) }

  api_key = decrypt(<<-EOT
    -----BEGIN AGE ENCRYPTED FILE-----
    YWdlLWVuY3J5cHRpb24ub3JnL3YxCi0+IFgyNTUxOSBmZ3R...
    -----END AGE ENCRYPTED FILE-----
    EOT
  )
}
```

Render with the private key, or a file containing the passphrase:

```sh
jordplate render --age-identity /mnt/secrets-store/age-key
jordplate render --age-passphrase-file /run/secrets/age-passphrase
```

To take the key or passphrase from an environment variable, pass it on
standard input. Copy it into an unexported shell variable first, so the
config's `env()`, `exec()` and hooks cannot see it:

```sh
pw=$AGE_PASSPHRASE; unset AGE_PASSPHRASE
printf '%s' "$pw" | jordplate render --age-passphrase-file /dev/stdin

key=$AGE_KEY; unset AGE_KEY
printf '%s\n' "$key" | jordplate render --age-identity /dev/stdin

# bash: process substitution leaves standard input free
jordplate render --age-passphrase-file <(printf '%s' "$pw")
```

Standard input can only be read once, so only one flag can use `/dev/stdin`;
in bash, give the other one a `<(...)`.

- Both flags read their file from any path (such as a Kubernetes CSI secrets
  mount), since they come from whoever runs jordplate, not from the config.
  During a key rotation, pass `--age-identity` once per key file, or put
  several keys in one file.
  One trailing newline is stripped from the passphrase file.
- Without either flag, `decrypt()` fails.
- `--dry-run` never decrypts and needs no key: each `decrypt()` call returns
  `ENCRYPTED`, so previews show the placeholder. Values that are not valid age armor, or whose age header is
  damaged, still fail; damage further into a value only shows up when it is
  decrypted. An entire
  file encrypted as one value can be decrypted (`yamldecode(decrypt(file(...)))`)
  but not previewed, because dry-run cannot see its structure.
- Prefer key pairs when there are many values: age deliberately makes each
  passphrase-encrypted value expensive to decrypt (about 1 s and 256 MB).
- Rendered files contain the plaintext and are written with mode 0644.
- Known limits: secrets that are not valid UTF-8 are rejected (base64-encode
  binary secrets first); non-ASCII secrets may be NFC-normalized; and an error
  from something that consumes a decrypted value, such as `yamldecode`, or a
  secret used as a file path (`file()`, `{% include %}`), can quote part of it.

## Security

Treat a jordplate config and its templates like a script: review configs from
untrusted sources (pull requests, third-party repositories) before rendering
them, and never pass an `--allow-*` or `--age-*` flag for a config you have not
reviewed.

Without any flags, jordplate limits what a config can do:

| Capability | Default | Enable with |
| --- | --- | --- |
| Read environment variables (`env()`) | allowed | — |
| Read files inside the config directory (template sources, includes, `file()`, `tryfile()`, `fileexists()`, `fileset()`) | allowed | — |
| Write rendered files inside the config directory | allowed | — |
| Read or write files anywhere else | **blocked** | `--allow-any-path` |
| Write into a `.git` directory (even inside the config directory) | **blocked** | `--allow-any-path` |
| Make HTTP requests (`url_get()`) | **blocked** | `--allow-net` |
| Run commands (`exec()`, `pre_hook`, `post_hook`) | **blocked** | `--allow-exec` |
| Decrypt age values (`decrypt()`) | needs a key | `--age-identity` / `--age-passphrase-file` |

"The config directory" is the directory containing the HCL file. Confinement
uses Go's [`os.Root`](https://pkg.go.dev/os#Root): absolute paths, `..`
components and symlinks that lead outside the directory are rejected when the
file is opened, including symlinks committed to a repository. Symlinks inside
the directory must be relative. The flags are checked inside each function, so
`try()` and `can()` cannot be used to get around them.

What the defaults do **not** protect against:

- **Secrets in the environment.** `env()` can read any variable, including CI
  secrets, and a config can write the values into rendered files. Review
  rendered output from an untrusted config before committing or publishing it.
- **Files inside the config directory.** A config can overwrite anything in
  its own directory tree except `.git` directories (writes there, including
  through symlinks, are refused because `.git/config` and hooks can make git
  run commands). If the config sits at a repository root, that still includes
  files other tools execute, such as CI workflows, Makefiles and `.envrc`.
  Keep configs you do not control in a dedicated subdirectory.
- **`--dry-run` is not a sandbox.** It skips hooks and file writes, but still
  evaluates every HCL expression (except inside disabled template
  instances), including `env()`, file reads and (if enabled) `exec()` and
  `url_get()`.

## License

[MIT](LICENSE). 

Third-party dependency licenses are listed in
[THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md).
