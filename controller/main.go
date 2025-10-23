package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type WarmPool struct {
	mu    sync.RWMutex
	k8s   kubernetes.Interface
	redis *redis.Client
}

func NewWarmPool(k8s kubernetes.Interface, rdb *redis.Client) *WarmPool {
	return &WarmPool{
		k8s:   k8s,
		redis: rdb,
	}
}

// watchPods keeps Redis updated with available pod IPs from K8s
func (wp *WarmPool) watchPods(ctx context.Context) {
	for {
		watcher, err := wp.k8s.CoreV1().Pods("default").Watch(ctx, metav1.ListOptions{
			LabelSelector: "warmpool=true",
		})
		if err != nil {
			log.Printf("Error creating pod watcher: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}

		for event := range watcher.ResultChan() {
			pod, ok := event.Object.(*corev1.Pod)
			if !ok {
				continue
			}

			switch event.Type {
			case watch.Added, watch.Modified:
				if pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" {
					wp.redis.SAdd(ctx, "warmpool:available", pod.Status.PodIP)
					log.Printf("Added pod to available pool: %s", pod.Status.PodIP)
				}
			case watch.Deleted:
				if pod.Status.PodIP != "" {
					wp.redis.SRem(ctx, "warmpool:available", pod.Status.PodIP)
					log.Printf("Removed pod from available pool: %s", pod.Status.PodIP)
				}
			}
		}

		log.Println("Pod watcher connection closed, reconnecting...")
		time.Sleep(1 * time.Second)
	}
}

func (wp *WarmPool) popAvailablePod() (string, error) {
	ctx := context.Background()

	// Atomically pop a pod from available set
	podIP, err := wp.redis.SPop(ctx, "warmpool:available").Result()
	if err != nil {
		return "", fmt.Errorf("no pods available: %w", err)
	}

	return podIP, nil
}

func (wp *WarmPool) AssignPod(tenant string) (string, error) {
	wp.mu.Lock()
	defer wp.mu.Unlock()

	ctx := context.Background()

	// 1. Atomically pop pod from available
	podIP, err := wp.popAvailablePod()
	if err != nil {
		return "", err
	}

	// 2. Move to assigning state
	wp.redis.SAdd(ctx, "warmpool:assigning", podIP)

	// 3. Track assignment
	wp.redis.Set(ctx, "tenant:"+tenant, podIP, 0)
	wp.redis.Set(ctx, "pod:"+podIP, tenant, 0)

	log.Printf("Assigned %s -> %s", tenant, podIP)
	return podIP, nil
}

func (wp *WarmPool) createServiceAndIngress(tenant, podIP string) error {
	ctx := context.Background()
	resourceName := strings.ReplaceAll(tenant, ".", "-")

	// Create Service
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: resourceName,
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP,
			Selector: map[string]string{
				"warmpool": "true",
			},
			Ports: []corev1.ServicePort{
				{
					Port:       5432,
					TargetPort: intstr.FromInt(5432),
				},
			},
		},
	}

	_, err := wp.k8s.CoreV1().Services("default").Create(ctx, service, metav1.CreateOptions{})
	if err != nil {
		log.Printf("Error creating service: %v", err)
		return err
	}
	log.Printf("Created Service for %s", tenant)

	// Create Ingress
	pathTypePrefix := networkingv1.PathTypePrefix
	ingress := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name: resourceName,
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: stringPtr("nginx"),
			Rules: []networkingv1.IngressRule{
				{
					Host: tenant,
					IngressRuleValue: networkingv1.IngressRuleValue{
						HTTP: &networkingv1.HTTPIngressRuleValue{
							Paths: []networkingv1.HTTPIngressPath{
								{
									Path:     "/",
									PathType: &pathTypePrefix,
									Backend: networkingv1.IngressBackend{
										Service: &networkingv1.IngressServiceBackend{
											Name: resourceName,
											Port: networkingv1.ServiceBackendPort{
												Number: 5432,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	_, err = wp.k8s.NetworkingV1().Ingresses("default").Create(ctx, ingress, metav1.CreateOptions{})
	if err != nil {
		log.Printf("Error creating ingress: %v", err)
		return err
	}
	log.Printf("Created Ingress for %s", tenant)

	// Setup complete - remove from assigning
	wp.redis.SRem(ctx, "warmpool:assigning", podIP)
	log.Printf("Setup complete for %s -> %s", tenant, podIP)

	return nil
}

func stringPtr(s string) *string {
	return &s
}

type Controller struct {
	pool *WarmPool
}

func (c *Controller) handleConnection(clientConn net.Conn) {
	defer clientConn.Close()

	startTime := time.Now()
	tenant := "tenant-1.example.com"

	assignStart := time.Now()
	podIP, err := c.pool.AssignPod(tenant)
	assignDuration := time.Since(assignStart)
	if err != nil {
		log.Printf("No pods available: %v", err)
		return
	}

	dialStart := time.Now()
	backendConn, err := net.Dial("tcp", podIP+":5432")
	dialDuration := time.Since(dialStart)
	if err != nil {
		log.Printf("Failed to connect to pod: %v", err)
		return
	}
	defer backendConn.Close()

	totalSetupDuration := time.Since(startTime)

	log.Printf("[TIMING] Tenant: %s | Pod: %s | Assignment: %v | Dial: %v | Total Setup: %v",
		tenant, podIP, assignDuration, dialDuration, totalSetupDuration)

	// Create Service and Ingress async - if it fails, return pod to available
	go func() {
		err := c.pool.createServiceAndIngress(tenant, podIP)
		if err != nil {
			log.Printf("Failed to setup resources for %s, returning pod to pool", tenant)
			ctx := context.Background()
			// Return pod to available pool
			c.pool.redis.SRem(ctx, "warmpool:assigning", podIP)
			c.pool.redis.SAdd(ctx, "warmpool:available", podIP)
			// Clean up assignment tracking
			c.pool.redis.Del(ctx, "tenant:"+tenant)
			c.pool.redis.Del(ctx, "pod:"+podIP)
		}
	}()

	go io.Copy(backendConn, clientConn)
	io.Copy(clientConn, backendConn)
}

func getK8sClient() (kubernetes.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		kubeconfig := filepath.Join(os.Getenv("HOME"), ".kube", "config")
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return nil, err
		}
	}
	return kubernetes.NewForConfig(config)
}

func main() {
	k8s, err := getK8sClient()
	if err != nil {
		log.Fatalf("K8s client failed: %v", err)
	}

	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "redis:6379"
	}

	rdb := redis.NewClient(&redis.Options{
		Addr: redisAddr,
	})

	pool := NewWarmPool(k8s, rdb)

	ctx := context.Background()
	go pool.watchPods(ctx)

	controller := &Controller{
		pool: pool,
	}

	listener, err := net.Listen("tcp", ":5432")
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}
	defer listener.Close()

	log.Println("Controller starting on :5432")
	log.Println("Pod watcher started, syncing available pods to Redis")

	for {
		conn, err := listener.Accept()
		if err != nil {
			log.Printf("Accept error: %v", err)
			continue
		}
		go controller.handleConnection(conn)
	}
}
