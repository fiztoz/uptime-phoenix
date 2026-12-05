{{/* Opt-in public-host installer. No worker template calls these renderers. */}}
{{- define "phoenix.validateProbeInstaller" -}}
{{- $cfg := .Values.probes.sshInstall | default dict -}}
{{- if $cfg.enabled -}}
{{- if not .Values.probes.enabled -}}{{ fail "probes.sshInstall.enabled requires probes.enabled=true" }}{{- end -}}
{{- if not (has .Values.mode (list "all" "api" "split")) -}}{{ fail "probes.sshInstall.enabled requires an API workload (mode all, api or split)" }}{{- end -}}
{{- if or (empty $cfg.stageSecretName) (eq $cfg.stageSecretName .Values.probes.secretName) -}}
{{- fail "probes.sshInstall.stageSecretName must name a separate existing Secret containing stage.key" -}}
{{- end -}}
{{- if not (regexMatch "^.+@sha256:[0-9a-f]{64}$" (toString $cfg.downloadImage)) -}}{{ fail "probes.sshInstall.downloadImage must be digest-pinned" }}{{- end -}}
{{- range .Values.config.env -}}
{{- if has .name (list "PROBES_ENABLED" "PROBE_SECRET_KEY_FILE" "PROBE_SSH_INSTALL_ENABLED" "PROBE_STAGE_AUTHORITY_KEY_FILE" "PROBE_INSTALL_ARTIFACT_DIR" "PROBE_ENDPOINT_POLICY_FILE") -}}
{{- fail (printf "remove %s from config.env: probes.sshInstall wires the public-host installer and leaves endpoint policy unset" .name) -}}
{{- end -}}
{{- end -}}
{{- $r := $cfg.release | default dict -}}
{{- $version := toString $r.version -}}
{{- if or (gt (len $version) 64) (not (regexMatch "^[0-9]+[.][0-9]+[.][0-9]+(-[0-9A-Za-z-]+([.][0-9A-Za-z-]+)*)?$" $version)) -}}{{ fail "invalid probes.sshInstall.release.version" }}{{- end -}}
{{- if not (has $r.architecture (list "amd64" "arm64")) -}}{{ fail "probes.sshInstall.release.architecture must be amd64 or arm64" }}{{- end -}}
{{- range $name := list "helper" "probe" -}}
{{- $pin := get $r $name | default dict -}}
{{- if not (regexMatch "^[0-9a-f]{64}$" (toString $pin.sha256)) -}}{{ fail (printf "probes.sshInstall.release.%s requires a lowercase SHA-256 pin" $name) }}{{- end -}}
{{- $size := int64 $pin.bytes -}}
{{- if or (kindIs "bool" $pin.bytes) (lt $size 1) (gt $size 134217728) (ne (float64 $pin.bytes) (float64 $size)) -}}{{ fail (printf "probes.sshInstall.release.%s.bytes must be a positive integer <= 128 MiB" $name) }}{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "phoenix.probeInstallerEnv" -}}
- name: PROBE_SSH_INSTALL_ENABLED
  value: "true"
- name: PROBE_STAGE_AUTHORITY_KEY_FILE
  value: /etc/phoenix-installer/private/stage.key
- name: PROBE_INSTALL_ARTIFACT_DIR
  value: /opt/phoenix-installer/artifacts
{{- end -}}

{{- define "phoenix.probeInstallerMounts" -}}
- name: probe-stage-key
  mountPath: /etc/phoenix-installer/private
  subPath: private
  readOnly: true
- name: probe-install-artifacts
  mountPath: /opt/phoenix-installer/artifacts
  readOnly: true
{{- with .Values.probes.sshInstall.dockerArtifactClaim }}
- name: probe-docker-artifacts
  mountPath: /opt/phoenix-installer/artifacts/setup-docker.json
  subPath: setup-docker.json
  readOnly: true
- name: probe-docker-artifacts
  mountPath: /opt/phoenix-installer/artifacts/uptime-phoenix-probe_{{ $.Values.probes.sshInstall.release.version }}_oci
  subPath: uptime-phoenix-probe_{{ $.Values.probes.sshInstall.release.version }}_oci
  readOnly: true
{{- end }}
{{- end -}}

{{- define "phoenix.probeInstallerVolumes" -}}
- name: probe-stage-key-source
  secret:
    secretName: {{ .Values.probes.sshInstall.stageSecretName | quote }}
    defaultMode: 0440
    items:
      - key: stage.key
        path: stage.key
- name: probe-stage-key
  emptyDir:
    medium: Memory
    sizeLimit: 1Mi
- name: probe-install-artifacts
  emptyDir:
    sizeLimit: 256Mi
{{- with .Values.probes.sshInstall.dockerArtifactClaim }}
- name: probe-docker-artifacts
  persistentVolumeClaim:
    claimName: {{ . | quote }}
    readOnly: true
{{- end }}
{{- end -}}

{{- define "phoenix.probeInstallerInitContainers" -}}
- name: prepare-stage-key
  image: busybox:1.36
  securityContext:
    {{- toYaml .Values.containerSecurityContext | nindent 4 }}
  command:
    - sh
    - -ec
    - |
      umask 077
      mkdir -p /destination/private
      chmod 0700 /destination/private
      test "$(wc -c < /source/stage.key)" -eq 32
      tmp=$(mktemp /destination/private/.key.XXXXXX)
      trap 'rm -f "$tmp"' EXIT
      cp /source/stage.key "$tmp"
      chmod 0400 "$tmp"
      mv -f "$tmp" /destination/private/stage.key
  volumeMounts:
    - name: probe-stage-key-source
      mountPath: /source
      readOnly: true
    - name: probe-stage-key
      mountPath: /destination
- name: fetch-probe-release
  image: {{ .Values.probes.sshInstall.downloadImage | quote }}
  securityContext:
    {{- toYaml .Values.containerSecurityContext | nindent 4 }}
  workingDir: /artifacts
  env:
    {{- with .Values.probes.sshInstall.release }}
    - name: VERSION
      value: {{ .version | quote }}
    - name: ARCH
      value: {{ .architecture | quote }}
    - name: HELPER_SHA256
      value: {{ .helper.sha256 | quote }}
    - name: HELPER_BYTES
      value: {{ .helper.bytes | int64 | quote }}
    - name: PROBE_SHA256
      value: {{ .probe.sha256 | quote }}
    - name: PROBE_BYTES
      value: {{ .probe.bytes | int64 | quote }}
    {{- end }}
  command:
    - sh
    - -ec
    - |
      {{- .Files.Get "files/fetch-probe-release.sh" | nindent 6 }}
      {{- if .Values.probes.sshInstall.dockerArtifactClaim }}
      # Create mount points before the hub mounts this parent read-only.
      mkdir -p "uptime-phoenix-probe_${VERSION}_oci"
      touch setup-docker.json
      {{- end }}
  volumeMounts:
    - name: probe-install-artifacts
      mountPath: /artifacts
{{- end -}}
