# Payment Orchestration Gateway

```bash
git clone --recurse-submodules https://github.com/shoelfikar/payment-platform.git
```

Clone tanpa `--recurse-submodules` menghasilkan folder submodule kosong.

Satu API dan satu dashboard untuk mengelola Xendit, Midtrans, dan DOKU. Admin memilih provider untuk tiap metode bayar, dan pembayaran baru pindah ke provider cadangan saat provider utama terganggu.

> Proyek ini sedang dibangun. Fondasi F0 sudah ada, service pembayaran belum ditulis.

## Isi

| Path | Isi |
|---|---|
| `compose.yaml` | Kafka, Jaeger, dan Postgres opsional |
| `test/` | Uji yang membutuhkan container |
| `shared/` | Submodule [payment-shared](https://github.com/shoelfikar/payment-shared) |
| `dashboard/` | Submodule [payment-dashboard](https://github.com/shoelfikar/payment-dashboard) |

## Menjalankan

Dibutuhkan Go 1.27.5, Node.js 26, pnpm, dan Docker Compose.

```bash
cp .env.example .env              # lalu isi POSTGRES_PASSWORD
make up DOCKER_SSH_HOST=          # Docker di komputer ini
make test DOCKER_SSH_HOST=
```

Tanpa `DOCKER_SSH_HOST=`, container berjalan di host SSH `homelab.local`. Ganti nilainya untuk memakai server Docker lain.

Postgres ikut berjalan karena `.env.example` mengisi `COMPOSE_PROFILES=postgres`. Kosongkan nilai itu jika Anda memakai server Postgres 17 yang sudah ada.

Jaeger terbuka di `http://127.0.0.1:16686` pada komputer yang menjalankan Docker.

## Batasan

Hanya Xendit yang akan diuji ke sandbox asli. Midtrans dan DOKU memakai simulator, jadi belum terbukti cocok dengan provider aslinya.
