package digrpc_test

import (
	"context"
	"errors"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.yandex/di"
	"golang.yandex/di/digrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type caller struct{ name string }

// newCaller is where a call is validated: its status error is the call's.
func newCaller(c *digrpc.Call) (*caller, error) {
	md, _ := metadata.FromIncomingContext(c.Context)
	name := strings.Join(md.Get("x-caller"), ",")
	switch name {
	case "":
		return nil, status.Error(codes.Unauthenticated, "no x-caller")
	case "broken":
		return nil, errors.New("something the client should not read")
	}
	return &caller{name}, nil
}

// health is the whole service implementation, built per call.
type health struct {
	grpc_health_v1.UnimplementedHealthServer
	caller *caller
	log    *[]string
}

func (h *health) Check(context.Context, *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	*h.log = append(*h.log, "check by "+h.caller.name)
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

func (h *health) Watch(_ *grpc_health_v1.HealthCheckRequest, ss grpc.ServerStreamingServer[grpc_health_v1.HealthCheckResponse]) error {
	*h.log = append(*h.log, "watch by "+h.caller.name)
	return ss.Send(&grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_NOT_SERVING})
}

// serve registers health through Register on a server with the interceptor
// and one unary interceptor of the test's own, and returns a client.
func serve(t *testing.T, log *[]string, opts ...grpc.ServerOption) grpc_health_v1.HealthClient {
	t.Helper()
	app := di.Test(t)
	app.Use(digrpc.Module)
	app.Wire[*caller](newCaller).Scoped()
	app.Wire[*health](func(c *caller) *health {
		*log = append(*log, "build")
		return &health{caller: c, log: log}
	}).Scoped()
	app.Wire[*grpc.Server](func(ic digrpc.Interceptor) *grpc.Server {
		srv := grpc.NewServer(append(ic.Options(), opts...)...)
		digrpc.Register[*health](srv, &grpc_health_v1.Health_ServiceDesc)
		return srv
	})
	if err := app.Validate(di.Provided[*digrpc.Call]()).Err(); err != nil {
		t.Fatal(err)
	}
	return grpc_health_v1.NewHealthClient(dial(t, app.Get[*grpc.Server]()))
}

// dial serves srv over an in-memory listener and returns a connection to it.
func dial(t *testing.T, srv *grpc.Server) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func as(t *testing.T, name string) context.Context {
	t.Helper()
	return metadata.AppendToOutgoingContext(t.Context(), "x-caller", name)
}

func TestRegisterBuildsTheServicePerCall(t *testing.T) {
	var log []string
	client := serve(t, &log)
	res, err := client.Check(as(t, "ada"), &grpc_health_v1.HealthCheckRequest{})
	if err != nil || res.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("unary: %v, %v", res, err)
	}
	w, err := client.Watch(as(t, "bob"), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := w.Recv(); err != nil || msg.GetStatus() != grpc_health_v1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("stream: %v, %v", msg, err)
	}
	want := []string{"build", "check by ada", "build", "watch by bob"}
	if strings.Join(log, ",") != strings.Join(want, ",") {
		t.Errorf("log %q, want %q", log, want)
	}
}

func TestRegisterResolvesAfterTheInterceptors(t *testing.T) {
	var log []string
	seen := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		log = append(log, "interceptor "+info.FullMethod)
		if info.Server != nil {
			t.Error("the info names a server before the service is built")
		}
		return h(ctx, req)
	}
	client := serve(t, &log, grpc.ChainUnaryInterceptor(seen))
	if _, err := client.Check(as(t, "ada"), &grpc_health_v1.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	want := []string{"interceptor /grpc.health.v1.Health/Check", "build", "check by ada"}
	if strings.Join(log, ",") != strings.Join(want, ",") {
		t.Errorf("log %q, want %q", log, want)
	}
}

// A stream interceptor is handed the server as an argument: nil, as a unary
// one finds it in its info, since the service does not exist yet.
// (pre-1.0 review)
func TestRegisterHandsStreamInterceptorsNoServer(t *testing.T) {
	var servers []any
	seen := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		servers = append(servers, srv)
		return h(srv, ss)
	}
	var log []string
	client := serve(t, &log, grpc.ChainStreamInterceptor(seen))
	w, err := client.Watch(as(t, "ada"), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recv(); err != nil {
		t.Fatal(err)
	}
	if len(servers) != 1 || servers[0] != nil {
		t.Errorf("stream interceptor saw %#v, want one nil server", servers)
	}
}

// checking is a registrar that, like grpchan's HandlerMap, checks the
// implementation's type itself and so cannot take nil.
type checking struct{ impl any }

func (c *checking) RegisterService(desc *grpc.ServiceDesc, impl any) {
	if !reflect.TypeOf(impl).Implements(reflect.TypeOf(desc.HandlerType).Elem()) {
		panic("not an implementation")
	}
	c.impl = impl
}

// Only a *grpc.Server, which documents nil as its own, is given no
// implementation; another registrar is given a zero H. It passed before the
// change too; it pins the split. (pre-1.0 review)
func TestRegisterGivesAnotherRegistrarAnImplementation(t *testing.T) {
	var c checking
	digrpc.Register[*health](&c, &grpc_health_v1.Health_ServiceDesc)
	if _, ok := c.impl.(*health); !ok {
		t.Errorf("registrar given %#v, want a *health", c.impl)
	}
}

// A call scope declares its *Call, so Validate run there does not list it as
// unchecked. It passed before the change too, when the call was a Value; it
// pins the declared registration that replaced it. (pre-1.0 review)
func TestCallScopeDeclaresItsCall(t *testing.T) {
	app := di.Test(t)
	var v di.Validation
	handler := func(ctx context.Context, req any) (any, error) {
		s, _ := di.FromContext(ctx)
		v = s.Validate()
		return req, nil
	}
	if _, err := digrpc.New(app).Unary(t.Context(), nil, &grpc.UnaryServerInfo{FullMethod: "/pkg.Svc/Method"}, handler); err != nil {
		t.Fatal(err)
	}
	if v.Err() != nil || len(v.Unchecked) != 0 {
		t.Errorf("a call scope validated to %+v, want nothing to report", v)
	}
}

type tagKey struct{}

// tagUnary and tagStream are interceptors of the usual shape: each hands on
// a context with a value in it, as auth and tracing interceptors do.
func tagUnary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	return h(context.WithValue(ctx, tagKey{}, "ada"), req)
}

func tagStream(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	return h(srv, fakeStream{ServerStream: ss, ctx: context.WithValue(ss.Context(), tagKey{}, "bob")})
}

// tagged serves health through Register with the given interceptors after
// the digrpc ones, built from a caller that reads the tag off *Call.
func tagged(t *testing.T, tags *[]any, opts ...grpc.ServerOption) grpc_health_v1.HealthClient {
	t.Helper()
	app := di.Test(t)
	app.Use(digrpc.Module)
	app.Wire[*caller](func(c *digrpc.Call) *caller {
		*tags = append(*tags, c.Context.Value(tagKey{}))
		return &caller{c.Method}
	}).Scoped()
	var log []string
	app.Wire[*health](func(c *caller) *health { return &health{caller: c, log: &log} }).Scoped()
	app.Wire[*grpc.Server](func(ic digrpc.Interceptor) *grpc.Server {
		srv := grpc.NewServer(append(ic.Options(), opts...)...)
		digrpc.Register[*health](srv, &grpc_health_v1.Health_ServiceDesc)
		return srv
	})
	return grpc_health_v1.NewHealthClient(dial(t, app.Get[*grpc.Server]()))
}

func checkAndWatch(t *testing.T, client grpc_health_v1.HealthClient) {
	t.Helper()
	if _, err := client.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	w, err := client.Watch(t.Context(), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recv(); err != nil {
		t.Fatal(err)
	}
}

// What an interceptor between the digrpc one and the handler adds to the
// context is in the *Call the service is built from. (pre-1.0 review)
func TestRegisterBuildsFromTheHandlersContext(t *testing.T) {
	var tags []any
	checkAndWatch(t, tagged(t, &tags, grpc.ChainUnaryInterceptor(tagUnary), grpc.ChainStreamInterceptor(tagStream)))
	if !slices.Equal(tags, []any{"ada", "bob"}) {
		t.Errorf("constructors saw %v, want the tags the interceptors added: [ada bob]", tags)
	}
}

// A *Call resolved in the call's scope before the handler runs is the one the
// scope keeps: a key serves one value per scope. It passed before the change
// too; it pins the documented limit. (pre-1.0 review)
func TestRegisterKeepsACallResolvedBeforeIt(t *testing.T) {
	early := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		s, _ := di.FromContext(ctx)
		s.Get[*digrpc.Call]()
		return h(ctx, req)
	}
	var tags []any
	client := tagged(t, &tags, grpc.ChainUnaryInterceptor(early, tagUnary))
	if _, err := client.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tags, []any{nil}) {
		t.Errorf("constructor saw %v, want the context the early interceptor resolved the call with: [<nil>]", tags)
	}
}

type brokenStatus struct{ st *status.Status }

func (brokenStatus) Error() string                { return "private constructor error" }
func (e brokenStatus) GRPCStatus() *status.Status { return e.st }

// A failed build never dispatches to a zero service, even when the error
// reports a status whose Err is nil. (1.0 review)
func TestRegisterRejectsAnErrorWithoutAFailureStatus(t *testing.T) {
	for name, st := range map[string]*status.Status{"nil": nil, "OK": status.New(codes.OK, "")} {
		t.Run(name, func(t *testing.T) {
			app := di.Test(t)
			app.Wire[healthValue](func() (healthValue, error) { return healthValue{}, brokenStatus{st} })
			srv := grpc.NewServer(digrpc.New(app).Options()...)
			digrpc.Register[healthValue](srv, &grpc_health_v1.Health_ServiceDesc)
			client := grpc_health_v1.NewHealthClient(dial(t, srv))
			_, err := client.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{})
			if got := status.Convert(err); got.Code() != codes.Internal || strings.Contains(got.Message(), "private") {
				t.Errorf("Check = %v, want Internal without the constructor's text", err)
			}
		})
	}
}

func TestRegisterFailsTheCallWithTheConstructorsStatus(t *testing.T) {
	var log []string
	client := serve(t, &log)
	_, err := client.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{})
	if st := status.Convert(err); st.Code() != codes.Unauthenticated || st.Message() != "no x-caller" {
		t.Errorf("got %v, want Unauthenticated with the constructor's message", err)
	}
	_, err = client.Check(as(t, "broken"), &grpc_health_v1.HealthCheckRequest{})
	if st := status.Convert(err); st.Code() != codes.Internal || strings.Contains(st.Message(), "should not read") {
		t.Errorf("got %v, want Internal without the constructor's text", err)
	}
	if len(log) != 0 {
		t.Errorf("a rejected call built the service: %q", log)
	}
}

func TestRegisterLeavesUnimplementedMethodsAlone(t *testing.T) {
	var log []string
	client := serve(t, &log)
	_, err := client.List(as(t, "ada"), &grpc_health_v1.HealthListRequest{})
	if status.Code(err) != codes.Unimplemented {
		t.Errorf("List: %v, want Unimplemented from the embedded type", err)
	}
}

func TestRegisterWithoutTheInterceptorIsInternal(t *testing.T) {
	srv := grpc.NewServer()
	digrpc.Register[*health](srv, &grpc_health_v1.Health_ServiceDesc)
	conn := dial(t, srv)
	_, err := grpc_health_v1.NewHealthClient(conn).Check(t.Context(), &grpc_health_v1.HealthCheckRequest{})
	if st := status.Convert(err); st.Code() != codes.Internal || !strings.Contains(st.Message(), "Interceptor") {
		t.Errorf("got %v, want Internal naming the Interceptor", err)
	}
}

type notAHealth struct{}

func TestRegisterRejectsATypeThatDoesNotImplement(t *testing.T) {
	defer func() {
		msg, _ := recover().(string)
		if !strings.Contains(msg, "notAHealth does not implement") {
			t.Errorf("panic %q, want one naming the type", msg)
		}
	}()
	digrpc.Register[notAHealth](grpc.NewServer(), &grpc_health_v1.Health_ServiceDesc)
}

func TestRegisterAcceptsTheServiceInterface(t *testing.T) {
	var log []string
	app := di.Test(t)
	app.Use(digrpc.Module)
	app.Wire[*caller](newCaller).Scoped()
	app.Wire[grpc_health_v1.HealthServer](func(c *caller) grpc_health_v1.HealthServer {
		if c.name == "nobody" {
			return nil
		}
		log = append(log, "build")
		return &health{caller: c, log: &log}
	}).Scoped()
	srv := grpc.NewServer(digrpc.New(app).Options()...)
	digrpc.Register[grpc_health_v1.HealthServer](srv, &grpc_health_v1.Health_ServiceDesc)
	conn := dial(t, srv)
	client := grpc_health_v1.NewHealthClient(conn)

	if _, err := client.Check(as(t, "ada"), &grpc_health_v1.HealthCheckRequest{}); err != nil {
		t.Fatal("unary:", err)
	}
	w, err := client.Watch(as(t, "bob"), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recv(); err != nil {
		t.Fatal("stream:", err)
	}
	want := []string{"build", "check by ada", "build", "watch by bob"}
	if strings.Join(log, ",") != strings.Join(want, ",") {
		t.Errorf("log %q, want %q", log, want)
	}
	_, err = client.Check(as(t, "nobody"), &grpc_health_v1.HealthCheckRequest{})
	if st := status.Convert(err); st.Code() != codes.Internal || !strings.Contains(st.Message(), "nil") {
		t.Errorf("nil unary: %v, want Internal naming nil", err)
	}
	w, err = client.Watch(as(t, "nobody"), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recv(); status.Code(err) != codes.Internal {
		t.Errorf("nil stream: %v, want Internal", err)
	}
}

// A nil H is a nil pointer as much as a nil interface, and one inside the
// interface too: neither compares equal to nil as an any, and both reached
// the generated handler.
func TestRegisterRejectsATypedNilService(t *testing.T) {
	for name, register := range map[string]func(grpc.ServiceRegistrar, *grpc.ServiceDesc){
		"pointer":   digrpc.Register[*health],
		"interface": digrpc.Register[grpc_health_v1.HealthServer],
	} {
		t.Run(name, func(t *testing.T) {
			app := di.Test(t)
			app.Use(digrpc.Module)
			app.Wire[*health](func() *health { return nil }).Scoped()
			app.Wire[grpc_health_v1.HealthServer](func(h *health) grpc_health_v1.HealthServer { return h }).Scoped()
			srv := grpc.NewServer(digrpc.New(app).Options()...)
			register(srv, &grpc_health_v1.Health_ServiceDesc)
			client := grpc_health_v1.NewHealthClient(dial(t, srv))

			_, err := client.Check(t.Context(), &grpc_health_v1.HealthCheckRequest{})
			if st := status.Convert(err); st.Code() != codes.Internal || !strings.Contains(st.Message(), "nil") {
				t.Errorf("unary: %v, want Internal naming nil", err)
			}
			w, err := client.Watch(t.Context(), &grpc_health_v1.HealthCheckRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Recv(); status.Code(err) != codes.Internal {
				t.Errorf("stream: %v, want Internal", err)
			}
		})
	}
}

// TestRegisterServesAMethodNamedApartFromItsGoMethod: protoc-gen-go-grpc puts
// the proto name in MethodName and CamelCases the Go method, so an rpc
// get_user is served by GetUser.
func TestRegisterServesAMethodNamedApartFromItsGoMethod(t *testing.T) {
	var log []string
	app := di.Test(t)
	app.Use(digrpc.Module)
	app.Wire[*caller](newCaller).Scoped()
	app.Wire[*health](func(c *caller) *health { return &health{caller: c, log: &log} }).Scoped()
	desc := grpc_health_v1.Health_ServiceDesc
	desc.Methods = slices.Clone(desc.Methods)
	for i := range desc.Methods {
		desc.Methods[i].MethodName = strings.ToLower(desc.Methods[i].MethodName)
	}
	srv := grpc.NewServer(digrpc.New(app).Options()...)
	digrpc.Register[*health](srv, &desc)
	res := new(grpc_health_v1.HealthCheckResponse)
	if err := dial(t, srv).Invoke(as(t, "ada"), "/grpc.health.v1.Health/check", &grpc_health_v1.HealthCheckRequest{}, res); err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING || !slices.Equal(log, []string{"check by ada"}) {
		t.Errorf("got %v, log %q", res.GetStatus(), log)
	}
}

// healthValue serves health checks as a value rather than through a pointer.
type healthValue struct {
	grpc_health_v1.UnimplementedHealthServer
}

func (healthValue) Check(context.Context, *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}

// A service of a value type is served as one: another registrar is given its
// zero value, and a call resolves one that nothing about is nil.
func TestRegisterServesAValueType(t *testing.T) {
	var c checking
	digrpc.Register[healthValue](&c, &grpc_health_v1.Health_ServiceDesc)
	if _, ok := c.impl.(healthValue); !ok {
		t.Errorf("registrar given %#v, want a healthValue", c.impl)
	}
	app := di.Test(t)
	app.Use(digrpc.Module)
	app.Value(healthValue{})
	srv := grpc.NewServer(digrpc.New(app).Options()...)
	digrpc.Register[healthValue](srv, &grpc_health_v1.Health_ServiceDesc)
	if _, err := grpc_health_v1.NewHealthClient(dial(t, srv)).Check(t.Context(), &grpc_health_v1.HealthCheckRequest{}); err != nil {
		t.Fatal(err)
	}
}
