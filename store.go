package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	errBucketExists   = errors.New("bucket already exists")
	errBucketNotEmpty = errors.New("bucket is not empty")
	errNoSuchBucket   = errors.New("bucket does not exist")
	errNoSuchKey      = errors.New("object does not exist")
	errPayloadHash    = errors.New("request payload hash mismatch")
)

type store struct {
	root string
}

type objectInfo struct {
	Key         string    `json:"key"`
	ETag        string    `json:"etag"`
	Size        int64     `json:"size"`
	ContentType string    `json:"content_type,omitempty"`
	Modified    time.Time `json:"modified"`
}

func newStore(root string) (*store, error) {
	if err := os.MkdirAll(filepath.Join(root, "buckets"), 0750); err != nil {
		return nil, err
	}
	return &store{root: root}, nil
}

func (s *store) bucketsPath() string {
	return filepath.Join(s.root, "buckets")
}

func (s *store) bucketPath(bucket string) string {
	return filepath.Join(s.bucketsPath(), bucket)
}

func (s *store) createBucket(bucket string) error {
	err := os.Mkdir(s.bucketPath(bucket), 0750)
	if errors.Is(err, os.ErrExist) {
		return errBucketExists
	}
	if err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(s.bucketPath(bucket), "objects"), 0750); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(s.bucketPath(bucket), "metadata"), 0750); err != nil {
		return err
	}
	return nil
}

func (s *store) bucketExists(bucket string) bool {
	info, err := os.Stat(s.bucketPath(bucket))
	return err == nil && info.IsDir()
}

func (s *store) listBuckets() ([]bucketEntry, error) {
	entries, err := os.ReadDir(s.bucketsPath())
	if err != nil {
		return nil, err
	}
	buckets := make([]bucketEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || !validBucketName(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		buckets = append(buckets, bucketEntry{
			Name:         entry.Name(),
			CreationDate: info.ModTime().UTC(),
		})
	}
	return buckets, nil
}

func (s *store) deleteBucket(bucket string) error {
	if !s.bucketExists(bucket) {
		return errNoSuchBucket
	}
	entries, err := os.ReadDir(filepath.Join(s.bucketPath(bucket), "metadata"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			nested, err := os.ReadDir(filepath.Join(s.bucketPath(bucket), "metadata", entry.Name()))
			if err != nil {
				return err
			}
			if len(nested) > 0 {
				return errBucketNotEmpty
			}
		} else if strings.HasSuffix(entry.Name(), ".json") {
			return errBucketNotEmpty
		}
	}
	return os.RemoveAll(s.bucketPath(bucket))
}

func (s *store) putBucketCORS(bucket string, config corsConfiguration) error {
	if !s.bucketExists(bucket) {
		return errNoSuchBucket
	}
	if err := validateCORSConfiguration(config); err != nil {
		return err
	}
	config.XMLName = xml.Name{Space: s3XMLNamespace, Local: "CORSConfiguration"}
	data, err := xml.Marshal(config)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.bucketPath(bucket), "cors.xml"), data)
}

func (s *store) getBucketCORS(bucket string) (corsConfiguration, error) {
	if !s.bucketExists(bucket) {
		return corsConfiguration{}, errNoSuchBucket
	}
	data, err := os.ReadFile(filepath.Join(s.bucketPath(bucket), "cors.xml"))
	if errors.Is(err, os.ErrNotExist) {
		return corsConfiguration{}, errNoSuchCORSConfiguration
	}
	if err != nil {
		return corsConfiguration{}, err
	}
	var config corsConfiguration
	if err := xml.Unmarshal(data, &config); err != nil {
		return corsConfiguration{}, err
	}
	if config.XMLName.Local != "CORSConfiguration" ||
		(config.XMLName.Space != "" && config.XMLName.Space != s3XMLNamespace) ||
		validateCORSConfiguration(config) != nil {
		return corsConfiguration{}, fmt.Errorf("invalid stored CORS configuration")
	}
	return config, nil
}

func (s *store) deleteBucketCORS(bucket string) error {
	if !s.bucketExists(bucket) {
		return errNoSuchBucket
	}
	err := os.Remove(filepath.Join(s.bucketPath(bucket), "cors.xml"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *store) objectPaths(bucket, key string) (string, string) {
	sum := sha256.Sum256([]byte(key))
	name := hex.EncodeToString(sum[:])
	shard := name[:2]
	base := s.bucketPath(bucket)
	return filepath.Join(base, "objects", shard, name),
		filepath.Join(base, "metadata", shard, name+".json")
}

func (s *store) putObject(bucket, key, contentType string, body io.Reader) (objectInfo, error) {
	dataPath, metadataPath := s.objectPaths(bucket, key)
	if err := os.MkdirAll(filepath.Dir(dataPath), 0750); err != nil {
		return objectInfo{}, err
	}
	if err := os.MkdirAll(filepath.Dir(metadataPath), 0750); err != nil {
		return objectInfo{}, err
	}
	dataTemp, err := os.CreateTemp(filepath.Dir(dataPath), ".upload-*")
	if err != nil {
		return objectInfo{}, err
	}
	dataTempName := dataTemp.Name()
	defer os.Remove(dataTempName)

	md5Hash := md5.New()
	written, err := io.Copy(dataTemp, io.TeeReader(body, md5Hash))
	if err != nil {
		dataTemp.Close()
		return objectInfo{}, err
	}
	if err := dataTemp.Sync(); err != nil {
		dataTemp.Close()
		return objectInfo{}, err
	}
	if err := dataTemp.Close(); err != nil {
		return objectInfo{}, err
	}

	info := objectInfo{
		Key:         key,
		ETag:        hex.EncodeToString(md5Hash.Sum(nil)),
		Size:        written,
		ContentType: contentType,
		Modified:    time.Now().UTC(),
	}
	metadata, err := json.Marshal(info)
	if err != nil {
		return objectInfo{}, err
	}
	if err := os.Rename(dataTempName, dataPath); err != nil {
		return objectInfo{}, err
	}
	if err := writeAtomic(metadataPath, metadata); err != nil {
		return objectInfo{}, err
	}
	return info, nil
}

func (s *store) getObject(bucket, key string) (objectInfo, *os.File, error) {
	dataPath, metadataPath := s.objectPaths(bucket, key)
	raw, err := os.ReadFile(metadataPath)
	if errors.Is(err, os.ErrNotExist) {
		return objectInfo{}, nil, errNoSuchKey
	}
	if err != nil {
		return objectInfo{}, nil, err
	}
	var info objectInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return objectInfo{}, nil, err
	}
	if info.Key != key {
		return objectInfo{}, nil, errNoSuchKey
	}
	body, err := os.Open(dataPath)
	if errors.Is(err, os.ErrNotExist) {
		return objectInfo{}, nil, errNoSuchKey
	}
	if err != nil {
		return objectInfo{}, nil, err
	}
	return info, body, nil
}

func (s *store) deleteObject(bucket, key string) error {
	dataPath, metadataPath := s.objectPaths(bucket, key)
	if err := os.Remove(dataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(metadataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type objectListOptions struct {
	prefix            string
	delimiter         string
	startAfter        string
	maxKeys           int
	continuationToken string
}

func (s *store) listObjects(bucket string, options objectListOptions) (listBucketResult, error) {
	root := filepath.Join(s.bucketPath(bucket), "metadata")
	objects := make([]objectInfo, 0)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var info objectInfo
		if err := json.Unmarshal(raw, &info); err != nil {
			return fmt.Errorf("read object metadata %s: %w", path, err)
		}
		if strings.HasPrefix(info.Key, options.prefix) && info.Key > options.startAfter {
			objects = append(objects, info)
		}
		return nil
	})
	if err != nil {
		return listBucketResult{}, err
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })

	result := listBucketResult{IsTruncated: false}
	seenPrefixes := make(map[string]bool)
	items := make([]listItem, 0)
	for _, object := range objects {
		if options.delimiter != "" {
			remainder := strings.TrimPrefix(object.Key, options.prefix)
			if index := strings.Index(remainder, options.delimiter); index >= 0 {
				commonPrefix := options.prefix + remainder[:index+len(options.delimiter)]
				if !seenPrefixes[commonPrefix] {
					seenPrefixes[commonPrefix] = true
					items = append(items, listItem{prefix: commonPrefix})
				}
				continue
			}
		}
		items = append(items, listItem{object: &object})
	}
	sort.Slice(items, func(i, j int) bool {
		left, right := items[i].sortKey(), items[j].sortKey()
		return left < right
	})
	if len(items) > options.maxKeys {
		result.IsTruncated = true
		items = items[:options.maxKeys]
		if len(items) > 0 {
			lastKey := items[len(items)-1].sortKey()
			result.NextMarker = lastKey
			result.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(lastKey))
		}
	}
	result.ContinuationToken = options.continuationToken
	result.KeyCount = len(items)
	for _, item := range items {
		if item.object != nil {
			result.Contents = append(result.Contents, objectEntry{
				Key:          item.object.Key,
				LastModified: item.object.Modified.UTC(),
				ETag:         `"` + item.object.ETag + `"`,
				Size:         item.object.Size,
				StorageClass: "STANDARD",
			})
		} else {
			result.CommonPrefixes = append(result.CommonPrefixes, commonPrefix{Prefix: item.prefix})
		}
	}
	return result, nil
}

func decodeContinuationToken(token string) (string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) == 0 {
		return "", errInvalidArgument
	}
	return string(decoded), nil
}

type listItem struct {
	object *objectInfo
	prefix string
}

func (i listItem) sortKey() string {
	if i.object != nil {
		return i.object.Key
	}
	return i.prefix
}

func writeAtomic(path string, data []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".metadata-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, path)
}
