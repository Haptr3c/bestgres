package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/cmd/operator"

	"github.com/go-logr/logr"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/recorder"
)

var errProcessDead = errors.New("this process has crashed")

// simCall is a request that waits until the simulation lets it happen. All requests of all
// processes wait here, so the order in which they happen comes from the seed alone.
type simCall struct {
	process *simProcess
	caller  string
	what    string
	write   bool
	run     func() error
	done    chan error
}

// simProcess is a program that talks to the API server and can crash at any moment
type simProcess struct {
	sim      *simulation
	name     string
	operator bool
	dead     chan struct{}
	cancel   context.CancelFunc
	caches   map[string]*simInformer // only the operator has these
	handler  chan struct{}           // held while an event handler runs
	overlaps map[string]bool         // clusters whose disruption budget another operator changed last
}

func (p *simProcess) isDead() bool {
	select {
	case <-p.dead:
		return true
	default:
		return false
	}
}

func (p *simProcess) crash() {
	if !p.isDead() {
		close(p.dead)
		p.cancel()
	}
}

// do waits for its turn and then runs a request. The requests of a crashed process never happen.
func (p *simProcess) do(caller, what string, write bool, run func() error) error {
	if p.isDead() {
		return errProcessDead
	}
	call := &simCall{process: p, caller: caller, what: what, write: write, run: run, done: make(chan error, 1)}
	p.sim.submit(call)
	select {
	case err := <-call.done:
		return err
	case <-p.dead:
		return errProcessDead
	}
}

// simClient is the client of one controller
type simClient struct {
	client.Client // not set, so that a call the simulation does not know fails loudly
	process       *simProcess
	caller        string
	direct        bool // reads from the API server and not from the cache
}

func (c *simClient) describe(verb string, object runtime.Object, name string) string {
	return verb + " " + c.process.sim.server.kindOf(object).Kind + " " + name
}

func (c *simClient) Scheme() *runtime.Scheme     { return c.process.sim.server.scheme }
func (c *simClient) RESTMapper() meta.RESTMapper { return simMapper() }

func (c *simClient) Get(_ context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption) error {
	return c.process.do(c.caller, c.describe("get", object, key.Name), false, func() error {
		if c.direct || c.process.caches == nil {
			name := key.Name
			if name == simPodName {
				name = c.process.name
			}
			return c.process.sim.server.get(object, name)
		}
		gvk := c.process.sim.server.kindOf(object)
		found := c.process.informer(gvk).objects[key.Name]
		if found == nil {
			return apierrors.NewNotFound(resourceOf(gvk), key.Name)
		}
		copyInto(object, found)
		object.GetObjectKind().SetGroupVersionKind(gvk) // the cache of controller-runtime does this
		return nil
	})
}

func (c *simClient) List(_ context.Context, list client.ObjectList, options ...client.ListOption) error {
	sim := c.process.sim
	gvk := sim.server.kindOf(list)
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	applied := (&client.ListOptions{}).ApplyOptions(options)
	if applied.FieldSelector != nil || applied.Limit > 0 {
		panic("the simulation does not know these list options")
	}
	selector := labels.Everything()
	if applied.LabelSelector != nil {
		selector = applied.LabelSelector
	}
	return c.process.do(c.caller, "list "+gvk.Kind+" "+selector.String(), false, func() error {
		objects := sim.server.objects[gvk.Kind]
		if !c.direct && c.process.caches != nil {
			objects = c.process.informer(gvk).objects
		}
		return sim.server.listInto(list, objects, selector, sim.random.Shuffle)
	})
}

func (c *simClient) write(verb string, object client.Object, run func() error) error {
	return c.process.do(c.caller, c.describe(verb, object, object.GetName()), true, func() error {
		if c.process.operator {
			c.process.sim.checkWrite(c.process, verb, object)
		}
		err := run()
		if _, ok := object.(*policyv1.PodDisruptionBudget); ok && err == nil && c.process.operator {
			c.process.sim.budgetChanged(c.process, object.GetName())
		}
		object.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{}) // typed clients lose it
		return err
	})
}

func (c *simClient) Create(_ context.Context, object client.Object, _ ...client.CreateOption) error {
	return c.write("create", object, func() error { return c.process.sim.server.create(object) })
}

func (c *simClient) Update(_ context.Context, object client.Object, _ ...client.UpdateOption) error {
	return c.write("update", object, func() error { return c.process.sim.server.update(object, false) })
}

func (c *simClient) Patch(_ context.Context, object client.Object, patch client.Patch, _ ...client.PatchOption) error {
	return c.write("patch", object, func() error { return c.process.sim.server.patch(object, patch, false) })
}

func (c *simClient) Delete(_ context.Context, object client.Object, options ...client.DeleteOption) error {
	applied := (&client.DeleteOptions{}).ApplyOptions(options)
	return c.write("delete", object, func() error { return c.process.sim.server.delete(object, applied.Preconditions) })
}

func (c *simClient) Status() client.SubResourceWriter { return &simStatusClient{client: c} }

type simStatusClient struct {
	client.SubResourceWriter
	client *simClient
}

func (c *simStatusClient) Update(_ context.Context, object client.Object, _ ...client.SubResourceUpdateOption) error {
	return c.client.write("update status of", object, func() error { return c.client.process.sim.server.update(object, true) })
}

func (c *simStatusClient) Patch(_ context.Context, object client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
	return c.client.write("patch status of", object, func() error { return c.client.process.sim.server.patch(object, patch, true) })
}

// simInformer is the operator's copy of one kind. It follows the API server at its own pace, so it
// can be behind on one kind and current on another.
type simInformer struct {
	cache.Informer
	kind     string
	objects  map[string]client.Object
	position int // in the history of the kind
	handlers []toolscache.ResourceEventHandler
	pending  []toolscache.ResourceEventHandler // registered, but the first list was not delivered yet
	idle     chan struct{}                     // closed when the handlers are done
	synced   bool
}

func (p *simProcess) informer(gvk schema.GroupVersionKind) *simInformer {
	if p.caches[gvk.Kind] == nil {
		informer := &simInformer{kind: gvk.Kind, objects: map[string]client.Object{}, position: len(p.sim.server.history[gvk.Kind])}
		for name, object := range p.sim.server.objects[gvk.Kind] {
			informer.objects[name] = object
		}
		p.caches[gvk.Kind] = informer
	}
	return p.caches[gvk.Kind]
}

func (i *simInformer) AddEventHandlerWithOptions(handler toolscache.ResourceEventHandler, _ toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	i.pending = append(i.pending, handler)
	return i, nil
}

func (i *simInformer) HasSynced() bool { return i.synced && len(i.pending) == 0 }

func (i *simInformer) HasSyncedChecker() toolscache.DoneChecker { panic("not simulated") }

// behind tells whether there are changes the informer has not seen
func (i *simInformer) behind(server *simServer) bool { return i.position < len(server.history[i.kind]) }

// advance applies the next change. With relist it jumps to the current state, like a watch that was
// interrupted, and never sees what happened in between.
func (i *simInformer) advance(server *simServer, relist bool) []func() {
	history := server.history[i.kind]
	notifications := []func(){}
	apply := func(event simEvent) {
		name := event.object.GetName()
		old := i.objects[name]
		if event.deleted {
			delete(i.objects, name)
		} else {
			i.objects[name] = event.object
		}
		for _, handler := range i.handlers {
			switch {
			case event.deleted && old != nil:
				notifications = append(notifications, func() { handler.OnDelete(event.object) })
			case event.deleted:
			case old == nil:
				notifications = append(notifications, func() { handler.OnAdd(event.object, false) })
			default:
				notifications = append(notifications, func() { handler.OnUpdate(old, event.object) })
			}
		}
	}
	if !relist {
		apply(history[i.position])
		i.position++
		return notifications
	}
	i.position = len(history)
	for _, name := range sortedKeys(i.objects) {
		if server.objects[i.kind][name] == nil {
			apply(simEvent{object: i.objects[name], deleted: true})
		}
	}
	for _, name := range sortedKeys(server.objects[i.kind]) {
		if current := server.objects[i.kind][name]; i.objects[name] != current {
			apply(simEvent{object: current})
		}
	}
	return notifications
}

// simManager gives the controllers everything they need from a manager. SetupWithManager runs
// unchanged, with the real watches, predicates and work queues.
type simManager struct {
	manager.Manager
	process     *simProcess
	clients     int
	controllers []manager.Runnable
}

func (m *simManager) Add(controller manager.Runnable) error {
	m.controllers = append(m.controllers, controller)
	return nil
}
func (m *simManager) GetCache() cache.Cache          { return &simCache{process: m.process} }
func (m *simManager) GetScheme() *runtime.Scheme     { return m.process.sim.server.scheme }
func (m *simManager) GetRESTMapper() meta.RESTMapper { return simMapper() }
func (m *simManager) GetLogger() logr.Logger         { return logr.Discard() }
func (m *simManager) GetControllerOptions() config.Controller {
	return config.Controller{SkipNameValidation: ptr.To(true), RecoverPanic: ptr.To(false)}
}

// GetClient returns a client of its own to every controller, which tells their requests apart
func (m *simManager) GetClient() client.Client {
	m.clients++
	return &simClient{process: m.process, caller: fmt.Sprint(m.clients)}
}

// GetAPIReader returns a client that does not read from the cache
func (m *simManager) GetAPIReader() client.Reader {
	m.clients++
	return &simClient{process: m.process, caller: fmt.Sprint(m.clients), direct: true}
}

// GetEventRecorder returns a recorder that drops the Kubernetes events, because nothing depends on them
func (m *simManager) GetEventRecorder(string) recorder.EventRecorder { return simEvents{} }

type simEvents struct{ recorder.EventRecorder }

func (simEvents) Eventf(runtime.Object, runtime.Object, string, string, string, string, ...any) {}

type simCache struct {
	cache.Cache
	process *simProcess
}

func (c *simCache) GetInformer(_ context.Context, object client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	c.process.sim.mutex.Lock()
	defer c.process.sim.mutex.Unlock()
	return &lockedInformer{c.process.informer(c.process.sim.server.kindOf(object)), c.process.sim}, nil
}

func (c *simCache) WaitForCacheSync(context.Context) bool { return true }

// lockedInformer protects the registration of handlers, the only thing controllers do at once
type lockedInformer struct {
	*simInformer
	sim *simulation
}

func (i *lockedInformer) AddEventHandlerWithOptions(handler toolscache.ResourceEventHandler, options toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	i.sim.mutex.Lock()
	defer i.sim.mutex.Unlock()
	if _, err := i.simInformer.AddEventHandlerWithOptions(handler, options); err != nil {
		return nil, err
	}
	return i, nil
}

func (i *lockedInformer) HasSynced() bool {
	i.sim.mutex.Lock()
	defer i.sim.mutex.Unlock()
	return i.simInformer.HasSynced()
}

var simScheme = sync.OnceValue(func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, bestgresv1.AddToScheme} {
		if err := add(scheme); err != nil {
			panic(err)
		}
	}
	return scheme
})

var simMapper = sync.OnceValue(func() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper(nil)
	for gvk := range simScheme().AllKnownTypes() {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	return mapper
})

// startOperator starts the real operator with fresh caches
func (s *simulation) startOperator() {
	ctx, cancel := context.WithCancel(context.Background())
	s.operatorStarts++
	process := &simProcess{
		sim: s, name: fmt.Sprintf("operator-%d", s.operatorStarts), operator: true,
		dead: make(chan struct{}), cancel: cancel, caches: map[string]*simInformer{}, handler: make(chan struct{}, 1), overlaps: map[string]bool{},
	}
	s.operators = append(s.operators, process)
	s.log("start %s", process.name)
	mgr := &simManager{process: process}
	if err := operator.SetupControllers(mgr, simNamespace); err != nil {
		panic(err)
	}
	// One after the other, because the order of the first requests in a queue must not be a coincidence
	for _, controller := range mgr.controllers {
		s.running.Go(func() {
			if err := controller.Start(ctx); err != nil && !process.isDead() {
				panic(err)
			}
		})
		s.wait()
		for _, kind := range sortedKeys(process.caches) {
			informer := process.caches[kind]
			for _, handler := range informer.pending {
				informer.handlers = append(informer.handlers, handler)
				adds := []func(){}
				for _, name := range sortedKeys(informer.objects) {
					adds = append(adds, func() { handler.OnAdd(informer.objects[name], true) })
				}
				s.notify(process, informer, adds)
			}
			s.mutex.Lock()
			informer.pending = nil
			informer.synced = true
			s.mutex.Unlock()
		}
		s.sleep(1) // the controller polls for this
		s.wait()
	}
}

// notify runs event handlers in order. They can make requests, so this does not wait for them.
// Handlers run one at a time with a pause after each one. It ends when everything else is idle.
// Without it, two events for the same object would lead to one or two reconciles by coincidence.
func (s *simulation) notify(process *simProcess, informer *simInformer, notifications []func()) {
	if len(notifications) == 0 {
		return
	}
	previous := informer.idle
	idle := make(chan struct{})
	informer.idle = idle
	s.running.Go(func() {
		defer close(idle)
		if previous != nil {
			<-previous
		}
		for _, notification := range notifications {
			if process.isDead() {
				return
			}
			process.handler <- struct{}{}
			notification()
			time.Sleep(time.Nanosecond)
			<-process.handler
		}
	})
	s.wait()
}

func sortCalls(calls []*simCall) {
	sort.SliceStable(calls, func(i, j int) bool {
		a, b := calls[i], calls[j]
		if a.process.name != b.process.name {
			return a.process.name < b.process.name
		}
		if a.caller != b.caller {
			return a.caller < b.caller
		}
		return a.what < b.what
	})
}

func controlledBy(object, owner client.Object) bool {
	return !reflect.ValueOf(owner).IsNil() && metav1.IsControlledBy(object, owner)
}

func namesOf[T client.Object](objects []T) []string {
	names := []string{}
	for _, object := range objects {
		names = append(names, object.GetName())
	}
	return names
}
