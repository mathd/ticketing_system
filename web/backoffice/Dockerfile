# Build context = repo root (see compose.yaml): the pnpm workspace lockfile
# lives there. Node 25+ dropped the bundled corepack, so pnpm is installed
# directly, pinned to the root packageManager version (pnpm@12.22.0).
# @astrojs/node standalone bundles runtime deps into dist/server, so the
# runtime stage ships dist only.
FROM node:26.15.1-alpine3.24@sha256:dd6f241b9c59c6b93629e3b597f4581a834bce342b9834a68cd6cb264abe113f AS build
ENV CI=true ASTRO_TELEMETRY_DISABLED=1
WORKDIR /src
COPY package.json pnpm-workspace.yaml pnpm-lock.yaml ./
RUN npm install -g pnpm@12.22.0
# openapi-typescript output is committed; the spec is not needed in-image.
COPY web/api-types/ web/api-types/
COPY web/backoffice/ web/backoffice/
RUN pnpm install --frozen-lockfile --filter backoffice && pnpm --filter backoffice build

FROM node:26.15.1-alpine3.24@sha256:dd6f241b9c59c6b93629e3b597f4581a834bce342b9834a68cd6cb264abe113f
ENV HOST=0.0.0.0 PORT=8080 NODE_ENV=production
WORKDIR /app
COPY --from=build /src/web/backoffice/dist ./dist
COPY --from=build /src/web/backoffice/start.mjs /src/web/backoffice/credentials.mjs ./
EXPOSE 8080
USER node
# start.mjs, not entry.mjs: it refuses to start when the two staff credentials
# are missing or identical, BEFORE the server listens (TKT-194). Astro defers
# middleware to the first request, so a check there cannot fail the process.
CMD ["node", "start.mjs"]
