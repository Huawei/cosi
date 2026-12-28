/*
 Copyright (c) Huawei Technologies Co., Ltd. 2024-2024. All rights reserved.

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at
      http://www.apache.org/licenses/LICENSE-2.0
 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

// Package provider provides cosi standard interface
package provider

import (
	"context"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cosispec "sigs.k8s.io/container-object-storage-interface-spec"

	"github.com/huawei/cosi-driver/pkg/s3/agent"
	"github.com/huawei/cosi-driver/pkg/s3/errors"
	"github.com/huawei/cosi-driver/pkg/s3/policy"
	"github.com/huawei/cosi-driver/pkg/user/api"
	"github.com/huawei/cosi-driver/pkg/utils"
	"github.com/huawei/cosi-driver/pkg/utils/log"
)

// DriverGrantBucketAccess is used to grant access to an account
func (s *provisionerServer) DriverGrantBucketAccess(ctx context.Context,
	req *cosispec.DriverGrantBucketAccessRequest) (*cosispec.DriverGrantBucketAccessResponse, error) {
	log.AddContext(ctx).Infof("handle DriverGrantBucketAccess request, request is [%+v]", req)
	defer utils.RecoverPanic(ctx)

	// When processing the same bucket, it needs to add mutex lock.
	// Otherwise, policies will be overwritten abnormally in concurrent scenarios.
	s.keyLock.Lock(req.GetBucketId())
	defer s.keyLock.Unlock(req.GetBucketId())

	err := checkDriverGrantBucketAccessRequest(req)
	if err != nil {
		msg := fmt.Sprintf("check DriverGrantBucketAccessRequest failed, error is [%v]", err)
		log.AddContext(ctx).Errorf("%s", msg)
		return nil, status.Error(codes.Internal, msg)
	}

	bucketIdData, bcAccountSecret, err := fetchDataFromResourceId(req.GetBucketId(), s.K8sClient)
	if err != nil {
		msg := fmt.Sprintf("fetch data from resourceId [%s] failed, error is [%v]", req.GetBucketId(), err)
		log.AddContext(ctx).Errorf("%s", msg)
		return nil, status.Error(codes.Internal, msg)
	}

	err = checkBucketExistence(ctx, bcAccountSecret, bucketIdData.resourceName)
	if err != nil {
		msg := fmt.Sprintf("check bucket existence failed, error is [%v]", err)
		log.AddContext(ctx).Errorf("%s", msg)
		return nil, status.Error(codes.Internal, msg)
	}

	bacAccountSecret, err := s.K8sClient.CoreV1().Secrets(req.Parameters[accountSecretNamespace]).
		Get(ctx, req.Parameters[accountSecretName], metaV1.GetOptions{})
	if err != nil {
		msg := fmt.Sprintf("failed to get account secret from parameters, error is [%v]", err)
		log.AddContext(ctx).Errorf("%s", msg)
		return nil, status.Error(codes.Internal, msg)
	}

	userData, rollback, err := registerUser(ctx, req, bacAccountSecret)
	if err != nil {
		msg := fmt.Sprintf("register user failed, error is [%v]", err)
		log.AddContext(ctx).Errorf("%s", msg)
		return nil, status.Error(codes.Internal, msg)
	}

	err = setBucketPolicy(ctx, req, bcAccountSecret, userData, bucketIdData.resourceName)
	if err != nil {
		msg := fmt.Sprintf("set bucket policy about user failed, error is [%v]", err)
		log.AddContext(ctx).Errorln(msg)

		// Roll back with a request-independent context that keeps the requestID.
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		rollback(rollbackCtx)

		return nil, status.Error(codes.Internal, msg)
	}

	log.AddContext(ctx).Infof("handle DriverGrantBucketAccess request successfully")
	return &cosispec.DriverGrantBucketAccessResponse{
		AccountId:   assembleResourceId(bacAccountSecret.Namespace, bacAccountSecret.Name, req.GetName()),
		Credentials: buildCredentials(bcAccountSecret, userData),
	}, nil
}

func checkDriverGrantBucketAccessRequest(req *cosispec.DriverGrantBucketAccessRequest) error {
	if req.GetBucketId() == "" {
		return fmt.Errorf("empty bucket id")
	}

	if req.GetName() == "" {
		return fmt.Errorf("empty user name")
	}

	if req.GetAuthenticationType() == cosispec.AuthenticationType_IAM {
		return fmt.Errorf("IAM authentication type not implemented")
	}

	if req.GetAuthenticationType() != cosispec.AuthenticationType_Key {
		return fmt.Errorf("unknown authentication type")
	}

	// Req parameters are passed down from bucketAccessClass parameters
	_, exist := req.Parameters[accountSecretName]
	if !exist {
		return fmt.Errorf("account secret name value is empty")
	}

	_, exist = req.Parameters[accountSecretNamespace]
	if !exist {
		return fmt.Errorf("account secret namespace value is empty")
	}

	// BucketPolicyModel is optional
	policModel, exist := req.Parameters[bucketPolicyModel]
	if !exist {
		return nil
	}

	if policModel != bucketPolicyModelRW && policModel != bucketPolicyModelRO {
		return fmt.Errorf("invalid bucketPolicy model [%s]", policModel)
	}

	return nil
}

type userInfo struct {
	userArn         string
	accessKeyId     string
	accessSecretKey string
}

// registerUser creates or reuses the IAM user and issues a new AK; the returned
// rollback(ctx, true) deletes the AK, and the user too only if newly created by this call.
func registerUser(ctx context.Context, req *cosispec.DriverGrantBucketAccessRequest,
	bacAccountSecret *coreV1.Secret) (*userInfo, func(context.Context), error) {
	userName := req.GetName()

	userClient, err := buildClientFromSecret(ctx, bacAccountSecret)
	if err != nil {
		return nil, nil, fmt.Errorf("build client from secret failed, error is [%w]", err)
	}
	defer userClient.Close(ctx)

	var userArn string
	userCreated := false
	getUserResp, err := userClient.GetUser(ctx, &api.GetUserInput{UserName: userName})
	if err != nil {
		return nil, nil, fmt.Errorf("get user failed, error is [%w]", err)
	}

	// If user not exist, then create one.
	if getUserResp != nil {
		userArn = getUserResp.Arn
	} else {
		createUserResp, err := userClient.CreateUser(ctx, &api.CreateUserInput{UserName: userName})
		if err != nil {
			return nil, nil, fmt.Errorf("create user [%s] failed, error is [%w]", userName, err)
		}

		userArn = createUserResp.Arn
		userCreated = true
	}

	// If user access lost, a new one must be issued.
	accessResp, err := userClient.CreateUserAccess(ctx, &api.CreateUserAccessInput{UserName: userName})
	if err != nil {
		// Inline rollback: only the user created by this call is deleted; a reused user is kept.
		if userCreated {
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
			defer cancel()
			if _, delErr := userClient.DeleteUser(rollbackCtx, &api.DeleteUserInput{UserName: userName}); delErr != nil {
				log.AddContext(ctx).Errorf("rollback: delete user [%s] failed, error is [%v]", userName, delErr)
			}
		}

		return nil, nil, fmt.Errorf("create user [%s] access failed, error is [%w]", userName, err)
	}

	rollback := func(rollbackCtx context.Context) {
		rollbackCreatedResources(rollbackCtx, bacAccountSecret,
			userName, accessResp.AccessKeyId, userCreated)
	}

	return &userInfo{
		userArn:         userArn,
		accessKeyId:     accessResp.AccessKeyId,
		accessSecretKey: accessResp.SecretAccessKey,
	}, rollback, nil
}

// rollbackCreatedResources deletes the AK created by one registerUser call and the user
// too only if userCreated; failures are only logged, rollback never retries.
func rollbackCreatedResources(ctx context.Context, secret *coreV1.Secret,
	userName, accessKeyId string, userCreated bool) {
	userClient, err := buildClientFromSecret(ctx, secret)
	if err != nil {
		log.AddContext(ctx).Errorf("rollback: build client from secret failed, error is [%v]", err)
		return
	}
	defer userClient.Close(ctx)

	if _, err = userClient.DeleteUserAccess(ctx, &api.DeleteUserAccessInput{UserName: userName,
		AccessKeyId: accessKeyId}); err != nil {
		log.AddContext(ctx).Errorf("rollback: delete user [%s] access key [%s] failed, "+
			"error is [%v]", userName, accessKeyId, err)
	}

	if userCreated {
		if _, err = userClient.DeleteUser(ctx, &api.DeleteUserInput{UserName: userName}); err != nil {
			log.AddContext(ctx).Errorf("rollback: delete user [%s] failed, error is [%v]", userName, err)
		}
	}
}

func setBucketPolicy(ctx context.Context, req *cosispec.DriverGrantBucketAccessRequest,
	bcAccountSecret *coreV1.Secret, userData *userInfo, bucketName string) error {
	s3Agent, err := agent.NewS3Agent(
		agent.Config{
			SecretKey: string(bcAccountSecret.Data[sk]),
			AccessKey: string(bcAccountSecret.Data[ak]),
			Endpoint:  string(bcAccountSecret.Data[endpoint]),
			RootCA:    bcAccountSecret.Data[rootCA],
		})
	if err != nil {
		return fmt.Errorf("new s3 agent failed, error is [%v]", err)
	}

	bp, err := s3Agent.GetBucketPolicy(ctx, bucketName, errors.NewExceptionalErrCodes(errors.ErrNoSuchBucketPolicy))
	if err != nil {
		return fmt.Errorf("get bucket [%s] policy failed, error is [%v]", bucketName, err)
	}

	// Default action is RW model
	model := req.Parameters[bucketPolicyModel]
	actions := policy.AllowedReadWriteActions
	if model == bucketPolicyModelRO {
		actions = policy.AllowedReadActions
	}

	userName := req.GetName()
	statement := policy.NewStatementBuilder().
		WithSID(userName).
		WithEffect(policy.EffectAllow).
		WithPrincipals(userData.userArn).
		WithActions(actions).
		WithResources(bucketName).
		WithSubResources(bucketName).
		Build()
	if bp == nil {
		bp = policy.NewBucketPolicy(*statement)
	} else {
		bp = bp.ModifyStatement(*statement)
	}

	err = s3Agent.PutBucketPolicy(ctx, bucketName, bp, errors.EmptyExceptionalErrCodes)
	if err != nil {
		return fmt.Errorf("put bucket [%s] policy about user [%s] failed, "+
			"error is [%v]", bucketName, userName, err)
	}

	return nil
}

func buildCredentials(bcAccountSecret *coreV1.Secret, userData *userInfo) map[string]*cosispec.CredentialDetails {
	cred := &cosispec.CredentialDetails{
		Secrets: map[string]string{
			accessAk: userData.accessKeyId,
			accessSk: userData.accessSecretKey,
			endpoint: string(bcAccountSecret.Data[endpoint]),
		},
	}
	credDetails := make(map[string]*cosispec.CredentialDetails)
	credDetails[s3Protocol] = cred

	return credDetails
}

func checkBucketExistence(ctx context.Context, bcAccountSecret *coreV1.Secret, bucketName string) error {
	s3Agent, err := agent.NewS3Agent(
		agent.Config{
			SecretKey: string(bcAccountSecret.Data[sk]),
			AccessKey: string(bcAccountSecret.Data[ak]),
			Endpoint:  string(bcAccountSecret.Data[endpoint]),
			RootCA:    bcAccountSecret.Data[rootCA],
		})
	if err != nil {
		return fmt.Errorf("new s3 agent failed, error is [%v]", err)
	}

	return s3Agent.CheckBucketExist(ctx, bucketName)
}
