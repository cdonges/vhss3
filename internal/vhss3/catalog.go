package vhss3

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var ErrNoSuchBucket = errors.New("no such bucket")

type Object struct {
	Bucket       string    `json:"bucket"`
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	ETag         string    `json:"etag"`
	VideoID      string    `json:"video_id"`
	LastModified time.Time `json:"last_modified"`
}

type Bucket struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

type catalogFile struct {
	Buckets []Bucket `json:"buckets"`
	Objects []Object `json:"objects"`
}

type Catalog struct {
	mu      sync.RWMutex
	path    string
	buckets map[string]time.Time
	objects map[string]map[string]Object
}

func OpenCatalog(path string) (*Catalog, error) {
	c := &Catalog{
		path:    path,
		buckets: make(map[string]time.Time),
		objects: make(map[string]map[string]Object),
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	var persisted catalogFile
	if err := json.Unmarshal(raw, &persisted); err != nil {
		return nil, err
	}
	for _, bucket := range persisted.Buckets {
		c.buckets[bucket.Name] = bucket.CreatedAt
		c.objects[bucket.Name] = make(map[string]Object)
	}
	for _, object := range persisted.Objects {
		if _, ok := c.buckets[object.Bucket]; !ok {
			return nil, errors.New("catalog contains an object for an unknown bucket")
		}
		c.objects[object.Bucket][object.Key] = object
	}
	return c, nil
}

func (c *Catalog) CreateBucket(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.buckets[name]; exists {
		return nil
	}
	c.buckets[name] = time.Now().UTC()
	c.objects[name] = make(map[string]Object)
	if err := c.persistLocked(); err != nil {
		delete(c.buckets, name)
		delete(c.objects, name)
		return err
	}
	return nil
}

func (c *Catalog) HasBucket(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.buckets[name]
	return ok
}

func (c *Catalog) Buckets() []Bucket {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := make([]Bucket, 0, len(c.buckets))
	for name, createdAt := range c.buckets {
		result = append(result, Bucket{Name: name, CreatedAt: createdAt})
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

func (c *Catalog) Put(object Object) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.buckets[object.Bucket]; !exists {
		return ErrNoSuchBucket
	}
	previous, hadPrevious := c.objects[object.Bucket][object.Key]
	c.objects[object.Bucket][object.Key] = object
	if err := c.persistLocked(); err != nil {
		if hadPrevious {
			c.objects[object.Bucket][object.Key] = previous
		} else {
			delete(c.objects[object.Bucket], object.Key)
		}
		return err
	}
	return nil
}

func (c *Catalog) Get(bucket, key string) (Object, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	object, ok := c.objects[bucket][key]
	return object, ok
}

func (c *Catalog) Delete(bucket, key, expectedVideoID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.buckets[bucket]; !exists {
		return false, ErrNoSuchBucket
	}
	object, exists := c.objects[bucket][key]
	if !exists || object.VideoID != expectedVideoID {
		return false, nil
	}
	delete(c.objects[bucket], key)
	if err := c.persistLocked(); err != nil {
		c.objects[bucket][key] = object
		return false, err
	}
	return true, nil
}

func (c *Catalog) List(bucket string) ([]Object, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	objects, ok := c.objects[bucket]
	if !ok {
		return nil, false
	}
	result := make([]Object, 0, len(objects))
	for _, object := range objects {
		result = append(result, object)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Key < result[j].Key
	})
	return result, true
}

func (c *Catalog) persistLocked() error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return err
	}
	persisted := catalogFile{
		Buckets: make([]Bucket, 0, len(c.buckets)),
		Objects: make([]Object, 0),
	}
	for bucket, createdAt := range c.buckets {
		persisted.Buckets = append(persisted.Buckets, Bucket{Name: bucket, CreatedAt: createdAt})
		for _, object := range c.objects[bucket] {
			persisted.Objects = append(persisted.Objects, object)
		}
	}
	sort.Slice(persisted.Buckets, func(i, j int) bool {
		return persisted.Buckets[i].Name < persisted.Buckets[j].Name
	})
	raw, err := json.Marshal(persisted)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.path), ".catalog-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, c.path)
}
