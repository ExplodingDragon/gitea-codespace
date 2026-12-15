FROM scratch

ARG TARGETARCH
ARG PROVIDER_VERSION
ARG PROVIDER_SOURCE
ARG PROVIDER_REVISION
COPY .tmp/${TARGETARCH}/ /provider/

LABEL org.opencontainers.image.title="Gitea Codespace Selkies Web IDE provider" \
      org.opencontainers.image.description="Selkies browser desktop and graphical applications for Gitea Codespace" \
      org.opencontainers.image.version=$PROVIDER_VERSION \
      org.opencontainers.image.source=$PROVIDER_SOURCE \
      org.opencontainers.image.revision=$PROVIDER_REVISION \
      org.opencontainers.image.licenses="MIT AND MPL-2.0 AND GPL-2.0-or-later" \
      dev.gitea.codespace.web-ide.metadata='{"metadataVersion":1,"protocolVersion":1,"provider":{"id":"selkies","name":"Selkies"},"optionsSchema":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","default":{},"properties":{"session":{"description":"Use builtin, an installed desktop session name, or an application argument array.","oneOf":[{"type":"string","minLength":1},{"type":"array","minItems":1,"prefixItems":[{"type":"string","minLength":1}],"items":{"type":"string"}}]},"settings":{"description":"Native Selkies settings without leading dashes. GPU selection is automatic. Set auto-gpu to a vendor, driver or device tree prefix (e.g. mali, panthor, qcom), or render-dri to a specific DRM render node.","type":"object","propertyNames":{"pattern":"^[a-z][a-z0-9_-]*$"},"additionalProperties":{"type":["string","number","boolean"]}}},"additionalProperties":false}}'
