//
// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.
//

package driver

import (
	"context"
	"crypto/rand"
	"encoding/base64"

	"github.com/ablecloud-team/ablestack-kubernetes-csi/pkg/cloud"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	sharedAuthNamespace = "mold-csi-auth"
	sharedAuthOwner     = "csi.cloudstack.apache.org/sharedfs-id"
)

func authClient() (kubernetes.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, "SharedFS credential service is unavailable")
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, "SharedFS credential service is unavailable")
	}

	return client, nil
}

func sharedCredentials(ctx context.Context, handle string, create bool) (map[string]string, error) {
	ref, err := sharedReference(handle)
	if err != nil {
		return nil, err
	}
	if ref.Protocol == cloud.SharedFSNFS || ref.Protocol == cloud.SharedFSNVMeOF || ref.Mode == cloud.SharedFSExisting {
		return map[string]string{}, nil
	}
	client, err := authClient()
	if err != nil {
		return nil, err
	}
	secrets := client.CoreV1().Secrets(sharedAuthNamespace)
	name := "pvc-" + ref.PVCID
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if create && apierrors.IsNotFound(err) {
		values, generateErr := newSharedCredentials()
		if generateErr != nil {
			return nil, status.Error(codes.Internal, "Unable to generate SharedFS credentials")
		}
		immutable := true
		secret, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Labels: map[string]string{sharedAuthOwner: ref.ID},
				Annotations: map[string]string{sharedAuthOwner: handle},
			},
			Immutable: &immutable, StringData: values,
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			secret, err = secrets.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return nil, status.Error(codes.PermissionDenied, "Check CSI service account access to mold-csi-auth")
		}
		if apierrors.IsNotFound(err) {
			return nil, status.Error(codes.FailedPrecondition, "PV stage Secret missing in mold-csi-auth; check the PV nodeStageSecretRef and restore the matching credentials")
		}

		return nil, status.Error(codes.Unavailable, "SharedFS stage secret is unavailable")
	}
	if secret.Labels[sharedAuthOwner] != ref.ID || secret.Annotations[sharedAuthOwner] != handle {
		return nil, status.Error(codes.FailedPrecondition, "SharedFS stage secret belongs to a different volume")
	}

	if len(secret.Data["username"]) == 0 || len(secret.Data["password"]) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "PV stage Secret requires username and password keys")
	}
	values := make(map[string]string, len(secret.Data))
	for key, value := range secret.Data {
		values[key] = string(value)
	}

	return values, nil
}

func newSharedCredentials() (map[string]string, error) {
	value := make([]byte, 12)
	if _, err := rand.Read(value); err != nil {
		return nil, err
	}

	return map[string]string{"username": "pvc-user", "password": base64.RawURLEncoding.EncodeToString(value)}, nil
}

func deleteSharedCredentials(ctx context.Context, handle string) error {
	ref, err := sharedReference(handle)
	if err != nil {
		return err
	}
	if ref.Protocol == cloud.SharedFSNFS || ref.Mode == cloud.SharedFSExisting {
		return nil
	}
	client, err := authClient()
	if err != nil {
		return err
	}
	secrets := client.CoreV1().Secrets(sharedAuthNamespace)
	name := "pvc-" + ref.PVCID
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return status.Error(codes.Unavailable, "Unable to verify the SharedFS stage secret")
	}
	if secret.Labels[sharedAuthOwner] != ref.ID || secret.Annotations[sharedAuthOwner] != handle {
		return status.Error(codes.FailedPrecondition, "SharedFS stage secret belongs to a different volume")
	}
	uid := secret.UID
	err = secrets.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !apierrors.IsNotFound(err) {
		return status.Error(codes.Unavailable, "Unable to remove the SharedFS stage secret")
	}

	return nil
}
