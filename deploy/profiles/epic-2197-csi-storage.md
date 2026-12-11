<!--
SPDX-License-Identifier: Apache-2.0
Licensed under the Apache License, Version 2.0.
https://www.apache.org/licenses/LICENSE-2.0
-->

# Epic #2197 CSI 볼륨과 프로파일

[상위 Epic #2197](https://github.com/ablecloud-team/ablestack-cloud/issues/2197)의 CSI 구현 및 릴리즈 검증을 이 저장소에서 담당한다.

## GFS2와 RBD

- `csi.cloudstack.apache.org`에서 Disk Offering으로 GFS2와 RBD의 RWO 볼륨을 선택한다. 두 백엔드에서 실제 backing pool을 대조한다.
- 192 대역에서 확인한 PVC 생성·attach·mount·쓰기·회수에 이어 노드 이동 후 재연결, 온라인 확장, 스냅샷 생성·복원 후 데이터 체크섬을 검증한다.
- 스냅샷 복원은 대상 오퍼링과 존을 확인한다. 같은 백엔드와 서로 다른 백엔드 조합을 구분하고, 지원 범위를 벗어난 요청은 할당 전에 실패하도록 한다. 같은 요청 재시도는 원본 스냅샷과 실제 오퍼링을 확인한다.

## SharedFS

Mold SharedFS의 기존 export는 `nfs.csi.k8s.io`가 제공하는 정적 RWX PV로 연결할 수 있다. [정적 PV와 PVC 예제](../../examples/k8s/sharedfs-rwx.yaml)

1. SharedFS의 NFS 서비스를 `V4_ONLY`로 구성하고, export ACL에 PV가 배치될 워커의 실제 클라이언트 IP를 등록한다.
2. 예제의 서버 주소, NFSv4 pseudo path, export UUID, 워커 이름과 PVC 네임스페이스를 실제 값으로 바꾼다. 각 export에 고유한 `volumeHandle`을 쓴다.
3. export의 소유자와 모드를 Mold에서 설정하고 애플리케이션에 해당 `runAsUser`와 `runAsGroup`을 적용한다. root squash 상태에서 CSI가 마운트 시점에 권한을 바꾸지 않도록 `mountPermissions: "0"`을 유지한다.
4. 기존 export를 정적 PV에 연결할 때는 `Retain`을 적용한다. PVC와 PV를 제거한 뒤에도 Mold의 export와 데이터가 남으므로 같은 export를 새 PV로 연결할 수 있다.

192 폐쇄망에서 Kubernetes NFS CSI v4.13.6을 사용해 두 워커의 NFSv4.1 읽기·쓰기, root squash, 워커 IP ACL과 재연결을 검증했다. [공식 NFS CSI 릴리즈](https://github.com/kubernetes-csi/csi-driver-nfs/releases/tag/v4.13.6) · [검증 이슈 #2203](https://github.com/ablecloud-team/ablestack-cloud/issues/2203)

## ISO에 전달할 산출물

Mold SHA256 인증을 유지하고 최소 볼륨·스냅샷 권한을 검증한다. 검증 완료한 driver와 sidecar 이미지 digest, manifest, snapshot CRD, profile 및 체크섬을 동일한 릴리즈에 게시하고 Kubernetes ISO에서 그 릴리즈를 고정해 소비한다.
