<p align="center">
  <a href="https://hyperbolic.ai">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset=".github/assets/HYP-Logo-Full-Light.svg">
      <source media="(prefers-color-scheme: light)" srcset=".github/assets/HYP-Logo-Full-Dark.svg">
      <img alt="Hyperbolic" src=".github/assets/HYP-Logo-Full-Dark.svg" width="300">
    </picture>
  </a>
</p>

# hyperbolic-go

[![Go Reference](https://pkg.go.dev/badge/github.com/HyperbolicLabs/hyperbolic-go.svg)](https://pkg.go.dev/github.com/HyperbolicLabs/hyperbolic-go)
[![CI](https://github.com/HyperbolicLabs/hyperbolic-go/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/HyperbolicLabs/hyperbolic-go/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

The official Go SDK for the [Hyperbolic](https://hyperbolic.ai) API. Use it to rent GPUs, manage storage volumes and SSH keys, and track your balance from Go.

The SDK is generated from Hyperbolic's published [OpenAPI specification](https://api.hyperbolic.ai/v2/openapi.json), so it covers the entire API and stays in step with it.

## Requirements

- Go 1.24 or later. CI tests the two most recent Go releases.
- A Hyperbolic API key. Create one under **Settings > API Keys** in the [dashboard](https://app.hyperbolic.ai/settings/api-keys).

## Installation

```console
go get github.com/HyperbolicLabs/hyperbolic-go
```

## Usage

### Quick start

This program prints your balance and the virtual machines you can rent now. Neither call spends money.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	hyperbolic "github.com/HyperbolicLabs/hyperbolic-go"
)

func main() {
	ctx := context.Background()
	client, err := hyperbolic.NewClient(os.Getenv("HYPERBOLIC_API_KEY"))
	if err != nil {
		log.Fatal(err)
	}

	balance, err := client.Balances.Get(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("balance: $%.2f\n", balance.BalanceCents/100)

	options, err := client.Rentals.Options(ctx)
	if err != nil {
		log.Fatal(err)
	}
	for _, o := range options {
		v, err := o.ValueByDiscriminator()
		if err != nil {
			continue // a machine type this version of the SDK does not know
		}
		if vm, ok := v.(hyperbolic.VirtualMachineOption); ok && vm.Enabled {
			fmt.Printf("%d x %s in %s: $%.2f/hour\n", vm.GPUCount, vm.GPUType, vm.Region, vm.CostPerHourCents/100)
		}
	}
}
```

### Renting a GPU

```go
created, err := client.Rentals.Create(ctx, hyperbolic.CreateRentalParams{
	RentalType: hyperbolic.RentalTypeVirtualMachine,
	GPUType:    hyperbolic.Ptr("h100"),
	GPUCount:   1,
	Region:     hyperbolic.Ptr("us-central-1"),
	Label:      hyperbolic.Ptr("train-run-42"),
})
if err != nil {
	return err // see "Retries and create safety" before retrying
}

// The API has no webhooks: poll until the rental is running.
found, err := client.Rentals.Get(ctx, hyperbolic.GetRentalParams{RentalID: created.RentalID})
if err != nil {
	return err
}
if active, err := found.AsActiveRentalLookup(); err == nil && active.Rental.Status == hyperbolic.RentalStatusRunning {
	for _, ep := range active.Rental.SSHEndpoints {
		fmt.Printf("ssh %s@%s -p %d\n", ep.User, ep.Host, ep.Port)
	}
}

// Stop paying.
if _, err := client.Rentals.Terminate(ctx, hyperbolic.TerminateRentalParams{RentalID: created.RentalID}); err != nil {
	return err
}
```

A rental is identified by its string `RentalID`. Money is in cents, including `CostPerHour` on a rental's current term.

### Services

The client groups the API's operations into services named after the specification's tags.

| Service | Methods |
|---|---|
| `Rentals` | `Options`, `Create`, `Get`, `ListActive`, `ListHistory`, `HasHistory`, `ActiveSummary`, `Update`, `Terminate`, `RebootInstance`, `AttachSSHKey`, `DetachSSHKey`, and reservations: `ReserveOptions`, `RequestReservation`, `ConversionQuote`, `ConvertToReserved`, `ExtensionQuote`, `ExtendReserved` |
| `StorageVolumes` | `Options`, `List`, `Create`, `Update`, `Attach`, `Terminate` |
| `SSHKeys` | `List`, `ListForRental`, `Create`, `Update`, `Delete` |
| `Balances` | `Get` |
| `APIKeys` | `List` |
| `Users` | `Me`, `UpdateMe`, `VerifyPhoneNumber`, `DeleteMe` |
| `Kubernetes` | `ListClusters`, `GetCluster`, `CreateCluster`, `DeleteCluster`, `RenameCluster`, `ScaleNodePool`, `Kubeconfig`, `GPUOffers`, `Options`. Not available yet: see below |

Each method takes a `context.Context` and, when the operation has inputs, one `...Params` struct. Its doc comment names the HTTP call it makes. Deprecated operations are left out.

### Managed Kubernetes clusters

> [!WARNING]
> The `Kubernetes` service is generated from the operations [hyperbolic-monorepo#2208](https://github.com/HyperbolicLabs/hyperbolic-monorepo/pull/2208) added, as [#2316](https://github.com/HyperbolicLabs/hyperbolic-monorepo/pull/2316) changes them, which the published API does not serve yet. Its methods answer 404 until the API deploys them.

A cluster has one GPU node group. A create names its GPU by an offer's `CanonicalGPUType` from `GPUOffers`, such as `h100`, and optionally the offer's region; without one it takes the cheapest region. `Options` lists the Kubernetes versions and add-ons a create can ask for. `CreateCluster` returns while the cluster is still `Pending`. Poll `GetCluster` until its `Ready` condition is `True`, then fetch its kubeconfig.

```go
created, err := client.Kubernetes.CreateCluster(ctx, params) // params.RequestID = uuid.New()
if err != nil {
	return err // a retry with the same RequestID and body returns the same cluster
}
for {
	c, err := client.Kubernetes.GetCluster(ctx, hyperbolic.GetKubernetesClusterParams{Name: created.Metadata.Name})
	if err != nil {
		return err
	}
	if c.Status != nil && c.Status.Conditions != nil && slices.ContainsFunc(*c.Status.Conditions, func(cond hyperbolic.KubernetesClusterCondition) bool {
		return cond.Type == "Ready" && cond.Status == "True"
	}) {
		break
	}
	time.Sleep(30 * time.Second)
}
```

A cluster is identified by `Metadata.Name`, which the server assigns. The name you create it with is its display name. `CreateCluster` is keyed by `RequestID`, a UUID you generate once per cluster: repeating a create with the same `RequestID` and body returns that cluster rather than a second one, so the client retries it like a read. Reusing a `RequestID` with a different body fails with a 409 `CONFLICT`. `Kubeconfig` returns a null `Kubeconfig` until the control plane is up. To withdraw a scale-up that is waiting for GPU capacity, call `ScaleNodePool` with `Cancel` set, `ExpectedNodeCount` set to the requested count and `NodeCount` to the count to return to. `ExampleKubernetesService_CreateCluster` in the [package reference](https://pkg.go.dev/github.com/HyperbolicLabs/hyperbolic-go) is a complete program.

### Configuration

`NewClient` takes options.

```go
client, err := hyperbolic.NewClient(apiKey,
	hyperbolic.WithUserAgent("my-scheduler/1.4.0"),
	hyperbolic.WithHTTPClient(&http.Client{Timeout: 10 * time.Second}),
	hyperbolic.WithRetryPolicy(hyperbolic.NoRetries()),
)
```

| Option | Default | Use it to |
|---|---|---|
| `WithBaseURL` | `https://api.hyperbolic.ai` | Point the client at another endpoint, such as a test server. |
| `WithHTTPClient` | An `http.Client` with a 30 second timeout | Set your own transport, proxy or timeout. |
| `WithUserAgent` | `hyperbolic-go/<version>` | Name your application in the `User-Agent` header, ahead of the SDK's own token. |
| `WithRetryPolicy` | `DefaultRetryPolicy()`, 3 attempts | Tune retries, or turn them off with `NoRetries()`. |

The base URL must use https, except for loopback test servers, so an API key never crosses a network unencrypted. The key never appears in `%v` or `%#v` output.

### Errors

Every API failure is an `*hyperbolic.APIError` with the HTTP status, the machine-readable `Code`, the message and the `Issues` the API listed. Helpers cover the common checks.

| Helper | True when |
|---|---|
| `IsOutcomeUnknown(err)` | A call that is not safe to repeat may or may not have taken effect |
| `IsNotFound(err)` | The object does not exist, including a lookup the API answered with null |
| `IsUnauthorized(err)` | The API key was rejected |
| `IsRateLimited(err)` | The request hit a rate limit. `APIError.RetryAfter` says how long to wait |
| `HasCode(err, hyperbolic.CodeInsufficientBalance)` | The API returned that error code |

### Retries and create safety

Calls that are safe to repeat are retried on 429, 502, 503, 504 and transport errors, with exponential backoff and jitter, honoring `Retry-After`. If the server asks to wait longer than `RetryPolicy.MaxDelay`, the client returns the error instead of blocking, so a controller can requeue.

Creating a rental is not idempotent, and the API has no idempotency key. A create that fails after the server applied it, through a 5xx, a timeout or a dropped connection, would rent the GPUs twice if retried blindly. The client retries such a call only on a 429 or when the connection never opened, the two cases where the server provably did not process it. Any other failure returns an error matching `ErrOutcomeUnknown`. This includes a successful HTTP response whose JSON cannot be decoded.

```go
created, err := client.Rentals.Create(ctx, params)
switch {
case errors.Is(err, hyperbolic.ErrOutcomeUnknown):
	// The rental may exist. Find it by label before creating another one.
	for r, err := range client.Rentals.ListActiveAll(ctx, hyperbolic.ListActiveRentalsParams{}) {
		...
	}
case err != nil:
	// Definite failure: nothing was created.
}
```

Set a `Label` you can recognize on every create so this lookup is possible. Which calls are safe to repeat is declared per operation in [`openapi/sdk.yaml`](openapi/sdk.yaml) and tested for each one.

### Pagination

List operations that return pages also have an `...All` method, a Go iterator over every item that fetches pages as it goes.

```go
for r, err := range client.Rentals.ListActiveAll(ctx, hyperbolic.ListActiveRentalsParams{}) {
	if err != nil {
		return err
	}
	fmt.Println(r.RentalID, r.Status)
}
```

### Types

- Optional request fields are pointers. Set them with `hyperbolic.Ptr(v)`.
- Nullable response fields are `nullable.Nullable[T]`. `Get()` returns the value and `IsNull()` reports an explicit null.
- Unions such as a rental's `CurrentTerm` have `Discriminator()`, `ValueByDiscriminator()` and an `As...` method per variant, such as `AsOnDemandTerm`.
- Enums are typed strings with a constant per known value, such as `RentalStatusRunning`. A value the SDK does not know yet still decodes, and `Valid()` reports whether it is known.

## Testing your code

`hyperbolictest` is an in-memory implementation of the API, generated from the same specification as the client. Use it instead of the real API in tests. It can inject the failures that matter.

```go
srv := hyperbolictest.NewServer(t)
client := srv.Client(t)

// Make the next create fail with a 502 after the rental was created.
srv.InjectFault(hyperbolictest.Fault{
	Method: http.MethodPost, Path: hyperbolictest.PathRentals,
	Status: http.StatusBadGateway, AfterCommit: true,
})
```

It also simulates status changes with `SetRentalStatus`, rentals ended by the platform with `TerminateExternally` and low balances with `SetBalance`. It starts with one saved SSH key, and `AddSSHKey` and `RentalSSHKeyIDs` set up and check the keys a rental gets. It counts requests, so a test can assert that a create was sent exactly once. Operations it does not model answer 501. `NewServer` takes a `testing.TB`, so Ginkgo suites pass `GinkgoTB()`.

It models managed Kubernetes clusters as hyperbolic-monorepo#2316 publishes them, ahead of the published API. A cluster moves along as `GetCluster` reads it: by default it is `Pending` when created, its control plane and kubeconfig come up on the first read and it is Ready on the second, and once deleted it reads as terminating once and is gone, a 404, on the next read. `SetClusterReadyAfter` and `SetClusterTeardownAfter` change those counts, zero meaning never on its own, and `SetClusterPhase` and `FinishClusterDeletion` move a cluster explicitly. Creates are idempotent on `RequestID` as on the API, and `SetKubernetesGPUOffers`, `SetKubernetesClusterOptions` and `SetBalance` set what a create or scale-up is checked against. `SetClusterCapacity` holds a cluster's scale-ups waiting for capacity, so they read as blocked and can be withdrawn with `Cancel`, and `SetClusterSSO(name, false)` makes its kubeconfig a 412. `Clusters` returns every cluster without moving it along.

## Documentation

- [Package reference](https://pkg.go.dev/github.com/HyperbolicLabs/hyperbolic-go): every type and method, with runnable examples
- [Hyperbolic documentation](https://docs.hyperbolic.ai): the platform, its GPUs and its API
- [OpenAPI specification](https://api.hyperbolic.ai/v2/openapi.json): the API contract this SDK is generated from
- [Releases](https://github.com/HyperbolicLabs/hyperbolic-go/releases): what changed in each version

## Versioning

hyperbolic-go follows [semantic versioning](https://semver.org/). Before 1.0 a minor version may change the Go API. The release notes call out every breaking change, and its pull request says what to change. Each release is checked against the exported API of the previous one, so the version number reflects what changed. The two most recent Go releases are supported, following Go's [release policy](https://go.dev/doc/devel/release#policy). [RELEASE.md](RELEASE.md) explains how releases are made.

## Getting help

- Report SDK bugs and feature requests by [opening an issue](https://github.com/HyperbolicLabs/hyperbolic-go/issues/new/choose).
- For your account, billing or the API itself, contact Hyperbolic support at [support@hyperbolic.ai](mailto:support@hyperbolic.ai) or through the chat in the [dashboard](https://app.hyperbolic.ai).
- Report security vulnerabilities privately, as [SECURITY.md](SECURITY.md) describes, never in a public issue.

## Contributing

Contributions are welcome. Most of the SDK is generated, so a change to its shape belongs in the specification, the overlay or the templates in [`openapi/`](openapi/) and [`internal/gen/`](internal/gen/), never in a `_gen.go` file. [CONTRIBUTING.md](CONTRIBUTING.md) explains the pipeline, the checks and the pull request process. Everyone taking part follows the [Code of Conduct](CODE_OF_CONDUCT.md).

## License

hyperbolic-go is licensed under the [Apache License 2.0](LICENSE). Copyright Hyperbolic Labs, Inc.
