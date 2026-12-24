# A Docker engine on Linux, used by run.sh to repeat on a Mac what CI does with containers. It has what the targets image,
# up, down and e2e* need. It lacks the tools for `make lint` and `make cover`, which need no Docker.
#
# Docker and Compose have the versions of GitHub's ubuntu-24.04 machines, so update them when GitHub does:
# https://github.com/actions/runner-images/blob/main/images/ubuntu/Ubuntu2404-Readme.md
FROM docker.io/library/golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS go
FROM docker.io/docker/compose-bin:v2.38.2@sha256:7676bfec9ec68ab90cb4035f9122d72863437133e26fcd075ece5260c5a79f8e AS compose

FROM docker.io/library/docker:28.0.4-dind@sha256:4de6a5668da5d138bf9c18b29d2702e43c8773daee085087ba4fac61a6d34b7f
RUN apk add --no-cache curl make
COPY --from=compose /docker-compose /usr/local/libexec/docker/cli-plugins/docker-compose
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH
WORKDIR /src
