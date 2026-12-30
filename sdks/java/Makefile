GIT_TAG               := $(shell git describe --exact-match --tags --abbrev=0 2> /dev/null || echo untagged)
ifeq ($(GIT_TAG),untagged)
# "SNAPSHOT" is "latest" for Java
VERSION               := 0.0.0-SNAPSHOT
else
# remove the "v" prefix, not allowed
VERSION               := $(patsubst v%,%,$(GIT_TAG))
endif

# work dir
WD                    := $(shell echo "`pwd`/client")

# The Maven Central plugin needs Maven 3.9.2 or later.
MVN = mvn -f $(WD) -s $(WD)/settings.xml

# GitHub Packages first, so a Maven Central failure doesn't block the existing release path.
# Run targets serially, even under make -j, so Central never starts before GitHub Packages has succeeded.
.NOTPARALLEL:
publish: publish-github publish-central

publish-github: generate
	# https://help.github.com/en/packages/using-github-packages-with-your-projects-ecosystem/configuring-apache-maven-for-use-with-github-packages
	$(MVN) deploy -DskipTests -DaltDeploymentRepository=github::default::https://maven.pkg.github.com/argoproj/argo-workflows

# Needs CENTRAL_TOKEN_USERNAME, CENTRAL_TOKEN_PASSWORD (a Central Portal user token),
# MAVEN_GPG_KEY (armoured private key) and MAVEN_GPG_PASSPHRASE.
publish-central: generate
	$(MVN) deploy -DskipTests -P central

generate:
	chmod -R 777 client || exit 0
	rm -rf $(WD)
	ARGO_JAVA_SDK_VERSION=$(VERSION) nix build --impure
	cp -r result/data/client ./client
	chmod -R u+w ./client

client/pom.xml: generate

# -P central checks the Maven Central profile builds; it only signs and uploads on deploy.
install: client/pom.xml
	mvn -f client -P central -Dgpg.skip install

test:
	../../hack/access-token.sh init
	kubectl delete wf --all
	env ARGO_TOKEN="`../../hack/access-token.sh get`" mvn -f tests test
