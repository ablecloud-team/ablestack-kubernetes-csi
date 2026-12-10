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

Mold가 관리하는 NFSv4 export를 NFS CSI로 마운트하는 RWX 경로를 검증한다. 워커 네트워크, POSIX 권한, ACL, export 소유권, 용량과 Retain/Delete 계약을 Mold와 함께 정의한다. 서로 다른 워커에서 쓰기 데이터와 재연결 결과를 확인한다.

## ISO에 전달할 산출물

Mold SHA256 인증을 유지하고 최소 볼륨·스냅샷 권한을 검증한다. 검증 완료한 driver와 sidecar 이미지 digest, manifest, snapshot CRD, profile 및 체크섬을 동일한 릴리즈에 게시하고 Kubernetes ISO에서 그 릴리즈를 고정해 소비한다.
