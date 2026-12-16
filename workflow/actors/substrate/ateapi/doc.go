// Package ateapi is a gRPC client for Agent Substrate's control API.
//
// ateapi.proto is a copy, unchanged, of api/ateapi/v1/ateapi.proto from
// https://github.com/agent-substrate/substrate at tag v1.1.0 (commit
// 16a64bfc), licensed under the Apache License, Version 2.0, as its header
// says. ateapi.pb.go and ateapi_grpc.pb.go are generated from it by
// `make codegen` (buf.gen.yaml). To move to a newer Substrate, copy the
// proto again, update the tag and commit here and in hack/substrate/env.sh,
// which pins the Substrate the e2e tests install, and regenerate.
package ateapi
