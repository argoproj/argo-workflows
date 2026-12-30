# The fake Agent Substrate for the actors e2e profile. The Tiltfile compiles
# the binary into dist/fakesubstrate/ and builds this with that directory as
# the context.
FROM gcr.io/distroless/static-debian13:latest@sha256:4c2cd1dee442c9a99924a378c7c126fac8fef14771579ef567c3f2bdd7a5122a
COPY fakesubstrate /bin/fakesubstrate
ENTRYPOINT [ "/bin/fakesubstrate" ]
