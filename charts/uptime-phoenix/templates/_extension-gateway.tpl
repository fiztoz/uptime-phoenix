{{/* All destinations come from this release's extension Services. Values
only enable the gateway, set its MCP route and bound the request size. */}}
{{- define "phoenix.validateExtensionGateway" -}}
{{- $ext := .ext -}}
{{- $api := $ext.api | default dict -}}
{{- if and (hasKey $ext "api") (not (kindIs "map" $ext.api)) }}
{{- fail "extensions[].api must be an object" }}
{{- end }}
{{- range $field, $_ := $api }}
{{- if not (has $field (list "enabled" "mcpPath" "maxRequestBytes")) }}
{{- fail (printf "unsupported extensions[].api field %q" $field) }}
{{- end }}
{{- end }}
{{- if and (hasKey $api "enabled") (not (kindIs "bool" $api.enabled)) }}
{{- fail "extensions[].api.enabled must be a boolean" }}
{{- end }}
{{- if $api.enabled }}
{{- $port := dig "port" 80 $ext | toJson -}}
{{- if or (not (regexMatch "^[1-9][0-9]{0,4}$" $port)) (gt (int $port) 65535) }}
{{- fail "gateway extension port must be an integer between 1 and 65535" }}
{{- end }}
{{- $limit := dig "maxRequestBytes" 10485760 $api | toJson -}}
{{- if or (not (regexMatch "^[1-9][0-9]{0,7}$" $limit)) (gt (int $limit) 67108864) }}
{{- fail "extensions[].api.maxRequestBytes must be between 1 and 67108864 bytes" }}
{{- end }}
{{- $path := $api.mcpPath | default "" -}}
{{- $segments := "^/([A-Za-z0-9._~-]+/)*[A-Za-z0-9._~-]+$" -}}
{{- range $label, $value := dict "path" $ext.path "mcpPath" $path }}
{{- if and (ne $value "") (or (not (kindIs "string" $value)) (not (regexMatch $segments $value)) (regexMatch "/[.]{1,2}(/|$)" $value)) }}
{{- fail (printf "gateway %s must be a clean absolute path made of URL-safe segments" $label) }}
{{- end }}
{{- end }}
{{- if or (eq $path "/api") (hasPrefix "/api/" $path) }}
{{- fail "extensions[].api.mcpPath overlaps the REST API" }}
{{- end }}
{{- if and $ext.identitySecret $ext.identityExistingSecret }}
{{- fail "identitySecret and identityExistingSecret are mutually exclusive" }}
{{- end }}
{{- if and $ext.identitySecret (or (not (kindIs "string" $ext.identitySecret)) (lt (len $ext.identitySecret) 32)) }}
{{- fail "extensions[].identitySecret must be a string of at least 32 bytes" }}
{{- end }}
{{- if and $ext.identitySecretKey (not $ext.identityExistingSecret) }}
{{- fail "identitySecretKey requires identityExistingSecret" }}
{{- end }}
{{- if $ext.identityExistingSecret }}
{{- $dnsName := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" -}}
{{- if or (not (regexMatch $dnsName $ext.identityExistingSecret)) (gt (len $ext.identityExistingSecret) 253) (eq $ext.identityExistingSecret (include "phoenix.fullname" .root)) }}
{{- fail "identityExistingSecret must name a separate Kubernetes Secret" }}
{{- end }}
{{- if and $ext.identitySecretKey (or (not (regexMatch "^[A-Za-z0-9._-]+$" $ext.identitySecretKey)) (gt (len $ext.identitySecretKey) 253)) }}
{{- fail "invalid identitySecretKey" }}
{{- end }}
{{- end }}
{{- range $var := $ext.env | default list }}
{{- if has $var.name (list "PHOENIX_IDENTITY_SECRET" "PHOENIX_EXTENSION_ID") }}
{{- fail (printf "gateway extension env %s is set by the chart" $var.name) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{- define "phoenix.gatewayKeyName" -}}
{{- printf "ext-%s-identity-secret" .id -}}
{{- end }}

{{/* Return base64 for the managed Secret. Preserve the stored bytes on
upgrade. External Secret contents are never read into the Helm release. */}}
{{- define "phoenix.gatewayManagedKey" -}}
{{- $key := include "phoenix.gatewayKeyName" .ext -}}
{{- if .ext.identitySecret -}}
{{- .ext.identitySecret | b64enc -}}
{{- else if hasKey .data $key -}}
{{- $value := get .data $key -}}
{{- if lt (len (b64dec $value)) 32 }}
{{- fail (printf "managed gateway key %s is shorter than 32 bytes" $key) }}
{{- end }}
{{- $value -}}
{{- else -}}
{{- randAlphaNum 48 | b64enc -}}
{{- end }}
{{- end }}

{{- define "phoenix.gatewayKeyRef" -}}
name: {{ .ext.identityExistingSecret | default (include "phoenix.fullname" .root) | quote }}
key: {{ .ext.identitySecretKey | default (include "phoenix.gatewayKeyName" .ext) | quote }}
{{- end }}

{{- define "phoenix.gatewaySignerEnv" -}}
{{- range $ext := .Values.extensions | default list }}
{{- if ($ext.api | default dict).enabled }}
- name: PHOENIX_EXT_IDENTITY_{{ $ext.id | toString | upper | replace "-" "_" }}
  valueFrom:
    secretKeyRef:
      {{- include "phoenix.gatewayKeyRef" (dict "root" $ "ext" $ext) | nindent 6 }}
{{- end }}
{{- end }}
{{- end }}

{{/* Roll signers and verifiers when a supplied value changes. Generated keys
do not appear in the fingerprint so independent offline renders stay stable. */}}
{{- define "phoenix.gatewayRotation" -}}
{{- range $ext := . }}
{{- if ($ext.api | default dict).enabled }}
{{ $ext.id }}:{{ $ext.identitySecret | default "" | sha256sum }}:{{ $ext.identityExistingSecret | default "" }}:{{ $ext.identitySecretKey | default "" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "phoenix.validateGatewayKeys" -}}
{{- $root := . -}}
{{- $identitySources := dict -}}
{{- $identityNames := dict -}}
{{- range $var := .Values.config.env | default list }}
{{- if or (eq $var.name "PHOENIX_EXTENSIONS") (hasPrefix "PHOENIX_EXT_IDENTITY_" $var.name) }}
{{- fail (printf "config.env %s is reserved for the extension catalog" $var.name) }}
{{- end }}
{{- end }}
{{- range $ext := .Values.extensions | default list }}
{{- $id := $ext.id | toString -}}
{{- if ($ext.api | default dict).enabled }}
{{- $source := "" -}}
{{- if $ext.identitySecret }}{{ $source = printf "value:%s" ($ext.identitySecret | sha256sum) }}
{{- else if $ext.identityExistingSecret }}{{ $source = printf "ref:%s/%s" $ext.identityExistingSecret ($ext.identitySecretKey | default (include "phoenix.gatewayKeyName" $ext)) }}
{{- end }}
{{- if and $source (hasKey $identitySources $source) }}
{{- fail "gateway extensions must use independent identity keys" }}
{{- end }}
{{- if $source }}{{ $_ := set $identitySources $source true }}{{ end -}}
{{- $name := default (include "phoenix.fullname" $root) $ext.identityExistingSecret -}}
{{- $keys := get $identityNames $name | default dict -}}
{{- $_ := set $keys (default (include "phoenix.gatewayKeyName" $ext) $ext.identitySecretKey) $id -}}
{{- $_ := set $identityNames $name $keys -}}
{{- end }}
{{- end }}
{{- range $ext := .Values.extensions | default list }}
{{- $name := $ext.envFromSecret | default "" -}}
{{- if and $name (hasKey $identityNames $name) }}
{{- $owners := uniq (values (get $identityNames $name)) -}}
{{- if or (eq $name (include "phoenix.fullname" $root)) (ne (len $owners) 1) (ne (first $owners) ($ext.id | toString)) }}
{{- fail "extension envFromSecret cannot import another gateway's identity keys or the Phoenix Secret" }}
{{- end }}
{{- end }}
{{- $db := $ext.database | default dict }}
{{- $refs := list (dict "name" ($db.secretName | default "") "key" ($db.secretKey | default "dsn")) -}}
{{- range $var := $ext.env | default list }}
{{- with ($var.valueFrom | default dict).secretKeyRef }}
{{- $refs = append $refs . -}}
{{- end }}
{{- end }}
{{- range $ref := $refs }}
{{- if hasKey (get $identityNames $ref.name | default dict) $ref.key }}
{{- fail "gateway identity keys cannot be reused as extension application credentials" }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
