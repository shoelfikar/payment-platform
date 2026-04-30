FROM schemathesis/schemathesis:4.36.5
WORKDIR /work
# This image has the free-threaded build of Python. Without the GIL, a connect
# with a timeout now and then fails with EAGAIN before it reaches the service.
ENV PYTHON_GIL=1
COPY test/schemathesis/schemathesis.toml test/schemathesis/hooks.py test/schemathesis/seed.py services/gateway-service/openapi.yaml ./
ENTRYPOINT ["sh", "-c", "python seed.py && exec schemathesis run openapi.yaml --url http://gateway-service:8080 \"$@\"", "run"]
