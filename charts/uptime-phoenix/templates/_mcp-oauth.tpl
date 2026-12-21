{{/*
OAuth for external MCP clients (opt-in). Rendered only into the pods that serve
the web API (deployment.yaml and deployment-api.yaml), the ones that also get
config.env. Mirrors the startup checks so a mistake fails at render time.
*/}}
{{- define "phoenix.mcpOAuthEnv" -}}
{{- $oauth := .Values.mcpOAuth | default dict -}}
{{- $clients := $oauth.clients | default list -}}
{{- if or $oauth.enabled $clients -}}
{{- range .Values.config.env | default list -}}
{{- if has .name (list "MCP_OAUTH_ENABLED" "MCP_OAUTH_CLIENTS") -}}
{{- fail (printf "remove %s from config.env: mcpOAuth.enabled and mcpOAuth.clients set it" .name) -}}
{{- end -}}
{{- end -}}
{{- $entries := list -}}
{{- range $i, $c := $clients -}}
{{- if not (kindIs "map" $c) -}}
{{- fail (printf "mcpOAuth.clients[%d] must be a map with id, name and redirectUri" $i) -}}
{{- end -}}
{{- range $k, $_ := $c -}}
{{- if not (has $k (list "id" "name" "redirectUri")) -}}
{{- fail (printf "mcpOAuth.clients[%d] has unknown field %q; use id, name and redirectUri" $i $k) -}}
{{- end -}}
{{- end -}}
{{- if not (and $c.id $c.name $c.redirectUri) -}}
{{- fail (printf "mcpOAuth.clients[%d] needs id, name and redirectUri" $i) -}}
{{- end -}}
{{- $entries = append $entries (dict "id" (toString $c.id) "name" (toString $c.name) "redirect_uri" (toString $c.redirectUri)) -}}
{{- end -}}
{{- if $oauth.enabled -}}
{{- if not $entries -}}
{{- fail "mcpOAuth.enabled requires at least one entry in mcpOAuth.clients" -}}
{{- end -}}
{{- $origin := .Values.config.publicUrl | default "" | trimSuffix "/" -}}
{{- if not (regexMatch `^https://([A-Za-z0-9.-]+|\[[0-9a-fA-F:]+\])(:[0-9]+)?$` $origin) -}}
{{- fail "mcpOAuth.enabled requires config.publicUrl to be an https origin with no path" -}}
{{- end -}}
{{- $trusted := false -}}
{{- range .Values.config.env | default list -}}
{{- if and (eq .name "TRUSTED_PROXY_CIDRS") (or .value .valueFrom) -}}{{- $trusted = true -}}{{- end -}}
{{- end -}}
{{- if not $trusted -}}
{{- fail "mcpOAuth.enabled requires config.env TRUSTED_PROXY_CIDRS to list the HTTPS proxy in front of Phoenix" -}}
{{- end }}
- name: MCP_OAUTH_ENABLED
  value: "true"
{{- end }}
- name: MCP_OAUTH_CLIENTS
  value: {{ toJson $entries | quote }}
{{- end -}}
{{- end -}}
