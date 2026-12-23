FROM node:22-alpine3.24

WORKDIR /app
COPY package.json package-lock.json* ./
RUN if [ -f package-lock.json ]; then \
      npm ci --omit=dev --ignore-scripts --no-audit --no-fund; \
    else \
      npm install --omit=dev --ignore-scripts --no-audit --no-fund; \
    fi
COPY src ./src
COPY bin ./bin

USER node
CMD ["node", "src/index.mjs"]
