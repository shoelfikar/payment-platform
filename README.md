# Payment Orchestration Gateway

One API and one payment page for three Indonesian payment providers: Xendit, Midtrans, and DOKU. Five Go services talk to each other over gRPC and Kafka. A Next.js app has the payment page for customers and the dashboard for admins.

This project is under development and runs only against the sandboxes of the providers. The services refuse live keys of Xendit and Midtrans. They call only the sandbox address of DOKU.

## What works

The table shows what the sandbox of each provider completed, from the create request to the final status.

| Provider | Payments | Refunds |
|---|---|---|
| Xendit | QRIS, BCA virtual account, OVO, DANA, ShopeePay | QRIS, DANA, ShopeePay |
| Midtrans | BCA virtual account | None |
| DOKU | BCA virtual account, OVO, DANA, ShopeePay | DANA, ShopeePay |

At Xendit, the refunds of QRIS and ShopeePay were tested with a part of the amount, not with the whole amount.

These parts work for every payment in the table:

- A merchant gets one payment for one order, also when the same request arrives twice.
- A customer pays on the payment page of this project, not on a page of the provider.
- A lost answer of a provider does not lose the payment. The system searches for it before it makes another one.
- If the first provider cannot be reached, a new payment goes to the next provider in the list of that method.
- A merchant gets a signed notification when a payment is paid.
- An admin sees payments, makes refunds, and handles money that did not settle an order.
- The audit log shows who changed the settings of the providers, with the old and the new values.

## Run the system

You need Git, Make, and Docker with Compose. You also need a Xendit account in test mode.

1. Clone the repository with its submodules.

	```bash
	git clone --recurse-submodules https://github.com/shoelfikar/payment-platform.git
	cd payment-platform
	```

2. Create your settings file.

	```bash
	cp .env.example .env
	```

3. Fill in these variables in `.env`.

	| Variable | Value |
	|---|---|
	| `POSTGRES_PASSWORD` | A password that you choose |
	| `GATEWAY_DB_PASSWORD`, `WEBHOOK_DB_PASSWORD`, `PAYMENT_DB_PASSWORD`, `PROVIDER_DB_PASSWORD`, `NOTIFICATION_DB_PASSWORD` | One password per service, with only letters and digits. `openssl rand -hex 24` makes one |
	| `CREDENTIALS_KEY` | The key that encrypts the provider credentials in the database. `openssl rand -base64 32` makes one |
	| `XENDIT_SECRET_KEY` | The secret key of your Xendit account in test mode. It starts with `xnd_development_` |
	| `XENDIT_WEBHOOK_TOKEN` | The webhook verification token from the Xendit dashboard |

4. Tell Make to use Docker on this computer. If you do not set this variable, Make uses Docker on the SSH host `homelab.local`.

	```bash
	export DOCKER_SSH_HOST=
	```

5. Start Postgres, and create one database and one user per service.

	```bash
	docker compose up -d --wait postgres
	make databases
	```

6. Build and start everything else.

	```bash
	make up
	```

	The command ends when every service is healthy.

## Create a payment

1. Create an API key. The command shows the key once.

	```bash
	make api-key MERCHANT=demo
	```

2. Put the value after `key` in a variable.

	```bash
	export API_KEY=<key>
	```

3. Create a QRIS payment of Rp10,000.

	```bash
	curl -i http://127.0.0.1:18080/v1/payments \
		-H "Authorization: Bearer $API_KEY" \
		-H "Idempotency-Key: $(uuidgen)" \
		-d '{"order_reference":"order-1","amount_idr":10000,"method":"qris"}'
	```

	The answer has the status 201 and a `checkout_url`.

4. Open the `checkout_url` in a browser. The page shows the QR code.

The [gateway-service README](https://github.com/shoelfikar/gateway-service#rules-for-merchants) has the rules for a merchant that calls this API. The pages and the dashboard are in Indonesian.

## Open the dashboard

1. Create an admin. The command shows the password once.

	```bash
	make admin EMAIL=admin@example.com
	```

2. Open `http://localhost:3000` and log in.

If Docker runs on another computer, forward the port first. Keep `localhost` in the address, because the browser does not store the login of this dashboard for other addresses without HTTPS.

```bash
ssh -N -L 3000:127.0.0.1:3000 <host>
```

## Receive notifications

This repository has an example merchant in `cmd/merchant-example/`. It checks the signature of each notification and writes `order paid` to its log.

1. Set these variables in `.env`.

	| Variable | Value |
	|---|---|
	| `COMPOSE_PROFILES` | `postgres,merchant` |
	| `MERCHANT_ID` | `demo`, the same name as in `make api-key` |
	| `MERCHANT_WEBHOOK_URL` | `http://merchant-example:8080/notifications` |
	| `MERCHANT_WEBHOOK_SECRET` | The output of the command below |

	```bash
	echo "whsec_$(openssl rand -base64 32)"
	```

2. Start the changed services.

	```bash
	make up
	```

The [notification-service README](https://github.com/shoelfikar/notification-service#notification-format) describes the format and what your own receiver must do.

## Use more providers

Xendit takes every payment until you change the settings. `.env.example` lists the variables for Midtrans and DOKU, with comments in Indonesian. The [provider-service README](https://github.com/shoelfikar/provider-service#configuration) explains them.

Run `make up` again to store the credentials. Then open **Provider** in the dashboard. There, an admin sets the order of the providers for each method, and switches payments and refunds on or off.

A variable such as `PROVIDERS_VA=doku,xendit` sets the order only for the first start of `provider-service`.

`provider-service` encrypts the credentials and stores them when it first starts with them. After that, it uses the stored credentials. To replace the credentials of a provider, set all of its variables in `.env`, and then run this command:

```bash
make credentials
```

The command replaces the credentials of every provider that has some in `.env`. It then restarts `provider-service`.

Keep a copy of `CREDENTIALS_KEY` outside the database. Without it, nobody can read the stored credentials.

## Use your own Postgres server

You can use a Postgres 17 server that runs in a Docker container.

1. Set `COMPOSE_PROFILES` to an empty value in `.env`.
2. Set `DATABASE_CONTAINER`, `DATABASE_SUPERUSER`, `DATABASE_HOST`, `DATABASE_NETWORK`, and `DATABASE_NETWORK_EXTERNAL`.
3. Run `make databases` and `make up`.

`make databases` changes only databases and users whose names start with `payment_`.

## Test the code

You need Go 1.27.5. Some tests start containers, so Docker must run. The dashboard has its own commands in [its README](https://github.com/shoelfikar/payment-dashboard#develop).

| Command | What it does |
|---|---|
| `make test` | Tests every Go module |
| `make lint` | Checks the format of the code and runs `go vet` |
| `make vuln` | Looks for known vulnerabilities in the code and its dependencies |
| `make fuzz` | Sends generated requests to the real services and compares each answer with the API contract |

`make fuzz` uses [Schemathesis](https://schemathesis.readthedocs.io). It starts its own databases and a fake Xendit in a network without internet access, and removes them at the end.

To run one test that needs a container, use `scripts/with-docker.sh`:

```bash
scripts/with-docker.sh go test -race -run '^TestNotificationIsInContract$' ./test
```

## How a payment moves through the system

1. `gateway-service` receives the request of the merchant and calls `payment-service` over gRPC.
2. `payment-service` stores the payment and its first attempt before it contacts a provider.
3. `provider-service` sends the create request to the provider once, and never repeats it by itself.
4. The customer pays on the payment page in `dashboard/`.
5. The provider sends a webhook. `webhook-service` checks and stores it, and publishes an event to the Kafka topic `provider.events.v1`.
6. `payment-service` reads the status and the amount from the API of the provider. Only that answer settles the payment.
7. `payment-service` publishes the result to `payment.events.v1`, and `notification-service` tells the merchant.

If the webhook does not arrive, `payment-service` still finds the payment. It asks the provider about each open attempt every minute.

One payment has one trace. Open Jaeger at `http://127.0.0.1:16686` and search for the `payment_id` tag, or for a `trace_id` from a log line.

## Repositories

Each service has its own repository, database, and Postgres user. This repository includes them as submodules.

| Path | Content |
|---|---|
| [`services/gateway-service/`](https://github.com/shoelfikar/gateway-service) | The public REST API, API keys, and admin logins |
| [`services/payment-service/`](https://github.com/shoelfikar/payment-service) | Payments, attempts, refunds, and reviews |
| [`services/provider-service/`](https://github.com/shoelfikar/provider-service) | The adapters for Xendit, Midtrans, and DOKU |
| [`services/webhook-service/`](https://github.com/shoelfikar/webhook-service) | The webhooks of the providers |
| [`services/notification-service/`](https://github.com/shoelfikar/notification-service) | The notifications to merchants |
| [`shared/`](https://github.com/shoelfikar/payment-shared) | The gRPC contracts and the Go code that the services share |
| [`dashboard/`](https://github.com/shoelfikar/payment-dashboard) | The payment page and the admin dashboard |
| `compose.yaml` | The services, the dashboard, Kafka, Jaeger, and an optional Postgres |
| `deploy/` | The Dockerfiles that `compose.yaml` uses. They build your local files |
| `cmd/` | The example merchant, a simulator of Midtrans and DOKU for tests, and the tools for sandbox tests |
| `test/` | The tests that involve several services |
