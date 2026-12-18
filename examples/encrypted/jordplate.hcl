# Encrypted values example. Run from this directory:
#
#   jordplate render --dry-run                     # no key needed; shows ENCRYPTED
#   jordplate render --age-identity demo-key.txt   # writes out/_jp-app-config.yaml
#
# In production the private key is not in the repository: it is mounted at
# runtime and passed with --age-identity (see demo-key.txt).

locals {
  # Values kept in a YAML file, decrypted one by one.
  secrets = { for k, v in yamldecode(file("secrets.yaml")) : k => decrypt(v) }

  # A single value can also live inline, in an indented heredoc.
  api_key = decrypt(<<-EOT
    -----BEGIN AGE ENCRYPTED FILE-----
    YWdlLWVuY3J5cHRpb24ub3JnL3YxCi0+IFgyNTUxOSBBRWVRYlMwcjJSc0ZaWE84
    T3Y5bk5ldTlIOFU1RG9telNwUS8wVTBXOEQ0Ck9wVUMybWRPWTI1TmIrUWFmUDFw
    YWxMa2NjeDNRV1F2YzZ0S1VtNXF0UnMKLS0tIG5Cd3g0S0JJcU5KMm5EUWF3VTlq
    TTNvcjJsZFpXU09GeVZKT2txYWRibzgKrvMdhivD6bRNSLFWaqVNZC2L8Ta1zAV8
    3HPDgBtq2rx+Cabu7VouXHJJZQEz+bFZ
    -----END AGE ENCRYPTED FILE-----
    EOT
  )
}

template "app_config" {
  source      = "app-config.yaml.j2"
  destination = "out/_jp-app-config.yaml"
  values = {
    db_host     = "postgres.internal"
    db_user     = "app"
    db_password = local.secrets.db_password
    api_key     = local.api_key
  }
}
