package read

import "testing"

func TestAPIPrefixUsedInAvatarAndAttachmentURLs(t *testing.T) {
	svc := New(nil, WithAPIPrefix("/custom/api/"))
	avatarID := "avatar-1"
	dto := ReadTransactionOut{}
	svc.applyOwnerIdentity(&dto, ownerIdentity{UserID: "u1", AvatarFileID: &avatarID})
	if dto.CreatedByAvatarURL == nil || *dto.CreatedByAvatarURL != "/custom/api/attachments/avatar-1" {
		t.Fatalf("owner avatar url = %v", dto.CreatedByAvatarURL)
	}
	infos := map[string]userInfo{"u1": {AvatarFileID: &avatarID, AvatarVersion: 7}}
	url := svc.avatarURL("u1", infos["u1"])
	if url == nil || *url != "/custom/api/profile/avatar/u1?v=7" {
		t.Fatalf("avatar url = %v", url)
	}
	ws := ReadTransactionOut{}
	svc.applyWorkspaceActors(&ws, txProjectionRow{CreatedByUserID: new("u1")}, "u1", infos)
	if ws.CreatedByAvatarURL == nil || *ws.CreatedByAvatarURL != "/custom/api/profile/avatar/u1?v=7" {
		t.Fatalf("workspace avatar url = %v", ws.CreatedByAvatarURL)
	}
}
