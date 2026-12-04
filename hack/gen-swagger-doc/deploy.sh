#!/usr/bin/env bash

set -exo pipefail

GITHUB_FQDN=github.com
API_REF_REPO=${API_REF_REPO:-kubevirt/api-reference}
API_REF_DIR=/tmp/api-reference
GITHUB_IO_FQDN="https://kubevirt.github.io/api-reference"

TARGET_DIR="$PULL_BASE_REF"
if [ -n "${DOCKER_TAG}" ]; then
    TARGET_DIR="$DOCKER_TAG"
fi
# The default branch was renamed from master to main, so nothing publishes to
# the legacy master/ directory anymore. Make sure a build triggered on a legacy
# master ref lands in main/ instead of resurrecting the stale copy.
if [ "${TARGET_DIR}" = "master" ]; then
    TARGET_DIR="main"
fi

git clone \
    "https://${GIT_USER_NAME}@${GITHUB_FQDN}/${API_REF_REPO}.git" \
    "${API_REF_DIR}" >/dev/null 2>&1
rm -rf "${API_REF_DIR}/${TARGET_DIR:?}/"*
mkdir -p ${API_REF_DIR}/${TARGET_DIR}
cp -f _out/apidocs/html/*.html "${API_REF_DIR}/${TARGET_DIR}/"

# The legacy master/ directory stopped being updated when the default branch
# was renamed to main, leaving a stale snapshot published at
# /api-reference/master/. Replace it with redirects to main/ so old links keep
# working. See https://github.com/kubevirt/kubevirt/issues/20103.
if [ -d "${API_REF_DIR}/master" ] && [ "${TARGET_DIR}" != "master" ]; then
    for page in "${API_REF_DIR}"/master/*.html; do
        page_name="$(basename "${page}")"
        cat >"${page}" <<__EOF__
<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>KubeVirt API</title>
<meta http-equiv="refresh" content="0; url=../main/${page_name}">
<script>window.location.replace("../main/${page_name}" + window.location.hash);</script>
</head>
<body>
<p>This page has moved. You will be redirected to
<a href="../main/${page_name}">../main/${page_name}</a>.</p>
</body>
</html>
__EOF__
    done
fi

cd "${API_REF_DIR}"

# Generate README.md file
cat >README.md <<__EOF__
# KubeVirt API Reference

Content of this repository is generated from OpenAPI specification of
[KubeVirt project](https://github.com/kubevirt/kubevirt) .

## KubeVirt API References

* [main](${GITHUB_IO_FQDN}/main/index.html)
__EOF__
find * -type d -regex "^v[0-9.]*" \
    -exec echo "* [{}](${GITHUB_IO_FQDN}/{}/index.html)" \; | sort -r --version-sort -t '[' --key 2 >>README.md

git config user.email "${GIT_AUTHOR_EMAIL:-kubevirtbot@redhat.com}"
git config user.name "${GIT_AUTHOR_NAME:-kubevirt-bot}"

# NOTE: exclude index.html from match, because it is static except commit hash.
if git status --porcelain | grep -v "index[.]html" | grep --quiet "^ [AM]"; then
    git add -A README.md "${TARGET_DIR}"/*.html
    git commit --message "API Reference update by KubeVirt Prow build ${BUILD_ID}"

    git push origin master >/dev/null 2>&1
    echo "API Reference updated for ${TARGET_DIR}."
else
    echo "API Reference hasn't changed."
fi
