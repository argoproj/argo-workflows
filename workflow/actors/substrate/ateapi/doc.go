// Package ateapi is a gRPC client for the part of Agent Substrate's control
// API that the substrate runtime calls.
//
// ateapi.proto is a copy, unchanged, of api/ateapi/v1/ateapi.proto from
// https://github.com/agent-substrate/substrate at tag v1.1.0 (commit
// 16a64bfc), licensed under the Apache License, Version 2.0, as its header
// says. ateapi.pb.go and ateapi_grpc.pb.go are generated from it by
// `make codegen` (buf.gen.yaml), for only the methods buf.gen.yaml lists
// under types and the messages and enums they use. A method the runtime
// starts calling must be added to that list. To move to a newer Substrate,
// copy the proto again, update the tag and commit here, and regenerate.
package ateapi
