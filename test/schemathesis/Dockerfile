FROM schemathesis/schemathesis:4.36.5
WORKDIR /work
COPY test/schemathesis/schemathesis.toml test/schemathesis/hooks.py test/schemathesis/seed.py services/gateway-service/openapi.yaml ./
ENTRYPOINT ["sh", "-c", "python seed.py && exec schemathesis run openapi.yaml --url http://gateway-service:8080 \"$@\"", "run"]
