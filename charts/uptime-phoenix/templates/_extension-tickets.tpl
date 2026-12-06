{{/* Validate ticket settings only for opted-in entries. */}}
{{- define "phoenix.validateLaunchTicket" -}}
{{- $ext := .ext -}}
{{- $mode := $ext.launchMode | default "ingress" -}}
{{- if not (has $mode (list "ingress" "ticket-v1")) -}}
{{- fail "extension launchMode must be ingress or ticket-v1" -}}
{{- end -}}
{{- if eq $mode "ticket-v1" -}}
{{- $ticket := $ext.launchTicket | default dict -}}
{{- $origin := .root.Values.config.publicUrl | trimSuffix "/" -}}
{{- $trusted := false -}}
{{- range .root.Values.config.env | default list -}}
{{- if and (eq .name "TRUSTED_PROXY_CIDRS") (or .value .valueFrom) -}}{{- $trusted = true -}}{{- end -}}
{{- end -}}
{{- if not $trusted -}}{{- fail "ticket-v1 requires config.env TRUSTED_PROXY_CIDRS for the terminating HTTPS proxy" -}}{{- end -}}
{{- if not (regexMatch `^https://([A-Za-z0-9.-]+|\\[[0-9a-fA-F:]+\\])(:[0-9]+)?$` $origin) -}}
{{- fail "ticket-v1 requires config.publicUrl to be an HTTPS origin" -}}
{{- end -}}
{{- if not (regexMatch "^(/[A-Za-z0-9_-]+)+$" $ext.path) -}}
{{- fail "ticket-v1 requires a canonical extension path" -}}
{{- end -}}
{{- if or (eq $ext.path "/_app") (hasPrefix "/_app/" $ext.path) -}}
{{- fail "ticket-v1 conflicts with the Phoenix asset path" -}}
{{- end -}}
{{- range .root.Values.extensions -}}
{{- if and (ne .id $ext.id) (or (hasPrefix (printf "%s/" $ext.path) .path) (hasPrefix (printf "%s/" (trimSuffix "/" .path)) $ext.path)) -}}
{{- fail "ticket-v1 requires disjoint extension paths" -}}
{{- end -}}
{{- end -}}
{{- $secret := required "ticket-v1 requires launchTicket.secretName" $ticket.secretName -}}
{{- $current := $ticket.currentKey | default "receiver" -}}
{{- $session := $ticket.sessionKey | default "session" -}}
{{- $previous := $ticket.previousKey | default "" -}}
{{- if or (eq $current $session) (eq $current $previous) (eq $session $previous) -}}
{{- fail "launchTicket receiver, previous and session keys must be distinct" -}}
{{- end -}}
{{- if and $ticket.redeemUrl (not (regexMatch `^https://([A-Za-z0-9.-]+|\\[[0-9a-fA-F:]+\\])(:[0-9]+)?/api/internal/extension-launch/v1/redeem$` $ticket.redeemUrl)) -}}
{{- fail "launchTicket.redeemUrl must be an HTTPS URL using the registered redemption path" -}}
{{- end -}}
{{- range $ext.env | default list -}}
{{- if or (hasPrefix "PHOENIX_LAUNCH_" .name) (and (eq .name "BASE_PATH") (ne (.value | default "") $ext.path)) -}}
{{- fail "extension env cannot override ticket settings or the registered base path" -}}
{{- end -}}
{{- end -}}
{{- else if $ext.launchTicket -}}
{{- fail "launchTicket settings require launchMode: ticket-v1" -}}
{{- end -}}
{{- end -}}

{{- define "phoenix.ticketHubMount" -}}
{{- range .Values.extensions -}}
{{- if eq (.launchMode | default "ingress") "ticket-v1" }}
- name: extension-launch-keys
  mountPath: /var/run/phoenix/extension-launch
  readOnly: true
{{- break -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "phoenix.ticketHubVolume" -}}
{{- $tickets := list -}}
{{- range .Values.extensions -}}
{{- if eq (.launchMode | default "ingress") "ticket-v1" -}}
{{- $tickets = append $tickets . -}}
{{- end -}}
{{- end -}}
{{- if $tickets }}
- name: extension-launch-keys
  projected:
    defaultMode: 0440
    sources:
      {{- range $tickets }}
      - secret:
          name: {{ .launchTicket.secretName | quote }}
          items:
            - key: {{ .launchTicket.currentKey | default "receiver" | quote }}
              path: {{ printf "%s/current" .id | quote }}
            {{- if .launchTicket.previousKey }}
            - key: {{ .launchTicket.previousKey | quote }}
              path: {{ printf "%s/previous" .id | quote }}
            {{- end }}
      {{- end }}
{{- end -}}
{{- end -}}

{{- define "phoenix.ticketReceiverEnv" -}}
{{- $ext := .ext -}}
{{- $origin := .root.Values.config.publicUrl | trimSuffix "/" -}}
{{- $baseConfigured := false -}}
{{- range $ext.env | default list -}}
{{- if eq .name "BASE_PATH" -}}{{- $baseConfigured = true -}}{{- end -}}
{{- end -}}
{{- if not $baseConfigured }}
- name: BASE_PATH
  value: {{ $ext.path | quote }}
{{- end }}
- name: PHOENIX_LAUNCH_MODE
  value: "ticket-v1"
- name: PHOENIX_LAUNCH_EXTENSION_ID
  value: {{ $ext.id | quote }}
- name: PHOENIX_LAUNCH_ORIGIN
  value: {{ $origin | quote }}
- name: PHOENIX_LAUNCH_REDEEM_URL
  value: {{ $ext.launchTicket.redeemUrl | default (printf "%s/api/internal/extension-launch/v1/redeem" $origin) | quote }}
- name: PHOENIX_LAUNCH_SECRET_FILE
  value: /var/run/phoenix/extension-receiver/current
- name: PHOENIX_LAUNCH_SESSION_KEY_FILE
  value: /var/run/phoenix/extension-receiver/session
{{- end -}}
