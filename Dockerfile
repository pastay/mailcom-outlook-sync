FROM node:22-alpine3.24 AS builder

WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund

FROM alpine:3.24

RUN apk add --no-cache libstdc++ libgcc ca-certificates \
  && addgroup -g 1000 node \
  && adduser -u 1000 -G node -s /sbin/nologin -D node

COPY --from=builder /usr/local/bin/node /usr/local/bin/node
WORKDIR /app
COPY --from=builder /app/node_modules ./node_modules
COPY package.json ./
COPY src ./src
COPY bin ./bin

USER node
CMD ["node", "src/index.mjs"]
